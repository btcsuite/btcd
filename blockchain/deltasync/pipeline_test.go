// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/blockchain/fullblocktests"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// ownDeployments returns the parameters with deployments of their own. A chain
// sets the clock of its deployments, so chains of tests that run at the same time
// can't share them.
func ownDeployments(params chaincfg.Params) chaincfg.Params {
	for i := range params.Deployments {
		d := &params.Deployments[i]
		d.DeploymentStarter = chaincfg.NewMedianTimeDeploymentStarter(
			d.DeploymentStarter.(*chaincfg.
				MedianTimeDeploymentStarter).StartTime(),
		)
		d.DeploymentEnder = chaincfg.NewMedianTimeDeploymentEnder(
			d.DeploymentEnder.(*chaincfg.
				MedianTimeDeploymentEnder).EndTime(),
		)
	}

	return params
}

// newChain returns a chain that has only the genesis block.
func newChain(t *testing.T, params *chaincfg.Params) *blockchain.BlockChain {
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "db"),
		wire.MainNet)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	copied := ownDeployments(*params)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: &copied,
		TimeSource: blockchain.NewMedianTime(),
		SigCache:   txscript.NewSigCache(1000),
	})
	require.NoError(t, err)

	return chain
}

// validate runs the blocks after the genesis block through a pipeline in random
// order, and returns the first error of any step.
func validate(t *testing.T, params *chaincfg.Params, blocks []*wire.MsgBlock,
	cfg Config) (*Result, error) {

	chain := newChain(t, params)
	for _, block := range blocks {
		_, err := chain.ProcessBlockHeader(
			&block.Header, blockchain.BFNone, false,
		)
		if err != nil {
			return nil, err
		}
	}
	archive, err := OpenArchive(filepath.Join(t.TempDir(), "blocks"))
	require.NoError(t, err)
	defer func() { require.NoError(t, archive.Close()) }()

	cfg.Chain, cfg.Archive = chain, archive
	cfg.Dir = filepath.Join(t.TempDir(), "tmp")
	cfg.Tip, cfg.Workers = int32(len(blocks)), 2
	p, err := New(cfg)
	require.NoError(t, err)

	for _, i := range rand.Perm(len(blocks)) {
		height := int32(i + 1)

		// The block gets its own copy, since hashes are cached in it.
		var buf bytes.Buffer
		require.NoError(t, blocks[i].Serialize(&buf))
		block, err := btcutil.NewBlockFromBytes(buf.Bytes())
		if err == nil {
			block.SetHeight(height)
			err = p.CheckBlock(height, block)
		}
		if err == nil {
			err = p.AddBlock(height, block)
		}
		if err != nil {
			p.Stop()
			_, _ = p.Wait()
			return nil, err
		}
	}

	return p.Wait()
}

// summarizeInOrder returns the summary of the UTXO set after a valid chain, by
// going through the blocks after the genesis block in order. A coinbase that
// repeats an earlier one overwrites its outputs.
func summarizeInOrder(blocks []*wire.MsgBlock) *Summary {
	utxos := make(map[wire.OutPoint]coindelta.Coin)
	for i, block := range blocks {
		for j, tx := range block.Transactions {
			for _, in := range tx.TxIn {
				delete(utxos, in.PreviousOutPoint)
			}
			op := wire.OutPoint{Hash: tx.TxHash()}
			for k, out := range tx.TxOut {
				if len(out.PkScript) > txscript.MaxScriptSize ||
					len(out.PkScript) > 0 &&
						out.PkScript[0] == txscript.OP_RETURN {

					continue
				}
				op.Index = uint32(k)
				utxos[op] = coindelta.Coin{
					Value: out.Value, Height: int32(i + 1),
					CoinBase: j == 0, PkScript: out.PkScript,
				}
			}
		}
	}

	hash, sum := NewMuHash(), &Summary{Coins: int64(len(utxos))}
	for op, c := range utxos {
		hash.Add(op, &c)
		sum.Amount += c.Value
	}
	sum.MuHash = hash.Sum()

	return sum
}

// TestFullBlocks compares the verdicts of the pipeline with the ones that the
// consensus tests of btcd expect, for every block they contain.
func TestFullBlocks(t *testing.T) {
	t.Parallel()
	groups, err := fullblocktests.Generate(false)
	require.NoError(t, err)

	params := &chaincfg.RegressionNetParams
	blocks := map[chainhash.Hash]*wire.MsgBlock{
		*params.GenesisHash: params.GenesisBlock,
	}

	named := make(map[string]*wire.MsgBlock)
	invalid := make(map[chainhash.Hash]bool)

	// branch returns the blocks from height 1 to the given one, or nil if
	// one of them is unknown.
	branch := func(block *wire.MsgBlock) []*wire.MsgBlock {
		var path []*wire.MsgBlock
		for block.BlockHash() != *params.GenesisHash {
			path = append(path, block)
			parent, ok := blocks[block.Header.PrevBlock]
			if !ok {
				return nil
			}
			block = parent
		}
		slices.Reverse(path)

		return path
	}

	cfg := DefaultConfig()
	cfg.Window, cfg.LeafWeight, cfg.SpillAt = 7, 50, 200
	cfg.MaxLogs = 1
	type rejection struct {
		name   string
		code   blockchain.ErrorCode
		blocks []*wire.MsgBlock

		// orphaned is set if a block before the last one is invalid too.
		orphaned bool
	}
	var (
		rejections []rejection
		tip        *wire.MsgBlock
		height     int32
	)
	for _, group := range groups {
		for _, instance := range group {
			switch e := instance.(type) {
			case fullblocktests.AcceptedBlock:
				hash := e.Block.BlockHash()
				blocks[hash] = e.Block
				named[e.Name] = e.Block
				delete(invalid, hash)
				if e.IsMainChain {
					tip, height = e.Block, e.Height
				}

			case fullblocktests.RejectedBlock:
				hash := e.Block.BlockHash()
				bad := e.Block
				if e.Name == "b12" {
					// This one is valid, and connects two
					// blocks of which the last is not.
					blocks[hash] = e.Block
					bad = named["b14"]
				}
				path := branch(bad)
				require.NotNil(t, path, e.Name)
				rejections = append(rejections, rejection{
					e.Name, e.RejectCode, path,
					invalid[e.Block.Header.PrevBlock],
				})

				// An altered copy of a valid block has the same
				// hash as the valid one.
				if blocks[hash] == nil {
					blocks[hash] = e.Block
					invalid[hash] = true
				}
			}
		}
	}

	t.Run("accept", func(t *testing.T) {
		path := branch(tip)
		require.Len(t, path, int(height))
		result, err := validate(t, params, path, cfg)
		require.NoError(t, err)
		defer func() { require.NoError(t, result.UTXOs.Close()) }()
		require.EqualValues(t, height, result.Stats.Verified)

		sum, err := Summarize(result.UTXOs, 3)
		require.NoError(t, err)
		require.Equal(t, summarizeInOrder(path), sum)
	})

	require.NotEmpty(t, rejections)
	t.Logf("%d invalid blocks", len(rejections))
	for _, r := range rejections {
		t.Run(r.name, func(t *testing.T) {
			_, err := validate(t, params, r.blocks, cfg)
			require.Error(t, err)

			// Unknown and overwritten coins are found by the join,
			// which has errors of its own.
			var rule blockchain.RuleError
			switch {
			case r.orphaned, r.code == blockchain.ErrMissingTxOut:
				return

			case r.code == blockchain.ErrOverwriteTx:
				require.ErrorIs(t, err,
					coindelta.ErrDuplicateCreate)
				return
			}
			require.ErrorAs(t, err, &rule)
			require.Equal(t, r.code, rule.ErrorCode, err)
		})
	}
}

// heavyChain returns a regtest chain that ends with a block whose inputs take
// long to check. The input with the given index is invalid, if there is one.
func heavyChain(t *testing.T, invalid int) []*wire.MsgBlock {
	const inputs = 3000
	params := &chaincfg.RegressionNetParams
	tip := params.GenesisBlock
	var chain []*wire.MsgBlock

	// The rules of BIP0016 hold from a time after that of the genesis block.
	now := txscript.Bip16Activation
	mine := func(txs ...*wire.MsgTx) *wire.MsgTx {
		height := int64(len(chain) + 1)
		script, err := txscript.NewScriptBuilder().AddInt64(height).
			AddInt64(0).Script()
		require.NoError(t, err)
		coinBase := wire.NewMsgTx(1)
		coinBase.AddTxIn(wire.NewTxIn(
			wire.NewOutPoint(&chainhash.Hash{}, 1<<32-1), script, nil,
		))
		coinBase.AddTxOut(wire.NewTxOut(
			50e8, []byte{txscript.OP_TRUE},
		))
		block := &wire.MsgBlock{
			Header: wire.BlockHeader{
				Version: 0x20000000, PrevBlock: tip.BlockHash(),
				Timestamp: now,
				Bits:      params.PowLimitBits,
			},
			Transactions: append([]*wire.MsgTx{coinBase}, txs...),
		}
		block.Header.MerkleRoot = blockchain.CalcMerkleRoot(
			btcutil.NewBlock(block).Transactions(), false,
		)
		target := blockchain.CompactToBig(block.Header.Bits)
		for {
			hash := block.BlockHash()
			if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
				break
			}
			block.Header.Nonce++
		}
		chain = append(chain, block)
		tip, now = block, now.Add(time.Minute)

		return coinBase
	}

	first := mine().TxHash()
	for range params.CoinbaseMaturity {
		mine()
	}

	fund := wire.NewMsgTx(1)
	fund.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&first, 0), nil, nil))
	script := append([]byte{txscript.OP_TRUE},
		bytes.Repeat([]byte{txscript.OP_HASH256}, 200)...)
	for i := range inputs {
		out := wire.NewTxOut(1000, script)
		if i == invalid {
			out.PkScript = []byte{txscript.OP_FALSE}
		}
		fund.AddTxOut(out)
	}
	mine(fund)

	hash, spend := fund.TxHash(), wire.NewMsgTx(1)
	for i := range uint32(inputs) {
		spend.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&hash, i), nil, nil))
	}
	spend.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_TRUE}))
	mine(spend)

	return chain
}

// TestLastBlockShared checks that a verifier without a block helps with the
// scripts of the last one, and that the outcome is the same as without help.
func TestLastBlockShared(t *testing.T) {
	t.Parallel()
	const invalid = 2345
	for _, i := range []int{-1, invalid} {
		chain := heavyChain(t, i)
		result, err := validate(
			t, &chaincfg.RegressionNetParams, chain, DefaultConfig(),
		)
		if i == invalid {
			var rule blockchain.RuleError
			require.ErrorAs(t, err, &rule)
			require.Equal(t, blockchain.ErrScriptValidation,
				rule.ErrorCode)
			require.ErrorContains(t, err, fmt.Sprintf("%v:%d",
				chain[len(chain)-1].Transactions[1].TxHash(), i))
			continue
		}
		require.NoError(t, err)
		require.Positive(t, result.Stats.Shares)
		require.EqualValues(t, len(chain), result.Stats.Verified)
		require.NoError(t, result.UTXOs.Close())
	}
}

// TestVerifierStays checks that a verifier helps others until the last of them is
// done, although there are no more blocks to hand out.
func TestVerifierStays(t *testing.T) {
	t.Parallel()
	p := &Pipeline{
		blocks: make(chan verifyTask), help: make(chan func()),
	}

	// This test is the second verifier, and has a block.
	p.verifiers.Store(2)
	close(p.blocks)
	left := make(chan struct{})
	go func() {
		defer close(left)
		p.verify()
	}()
	for range 3 {
		done := make(chan struct{})
		require.Eventually(t, func() bool {
			return p.offer(func() { close(done) })
		}, 10*time.Second, time.Millisecond)
		<-done
	}
	require.EqualValues(t, 3, p.shares.Load())

	require.Zero(t, p.verifiers.Add(-1))
	close(p.help)
	<-left
}

// TestMuHash checks the hash against the vector in Bitcoin Core's
// MuHash3072 unit test, {0} * {1} / {2}.
func TestMuHash(t *testing.T) {
	t.Parallel()
	element := func(b byte) *MuHash {
		h := NewMuHash()
		data := make([]byte, 32)
		data[0] = b
		h.insert(data)
		return h
	}
	h := element(0)
	h.Combine(element(1))
	h.multiply(element(2).product.ModInverse(
		element(2).product, muHashPrime,
	))
	require.Equal(t, "10d312b100cbd32ada024a6646e40d3482fcff103668d262"+
		"5f10002a607d5863", h.Sum().String())
}

// TestAssumeValid checks that only the scripts of an assumed valid block and its
// ancestors are trusted, and only if it is in the chain and deep enough.
func TestAssumeValid(t *testing.T) {
	t.Parallel()
	params := &chaincfg.RegressionNetParams
	b := (&branch{rng: rand.New(rand.NewPCG(9, 10))}).mine(150)
	other := b.fork(140).mine(20)
	const bad = 151
	b.spendBadly()
	b = b.fork(bad).mine(40)
	run := func(blocks []*wire.MsgBlock, assumed *wire.MsgBlock) error {
		cfg := DefaultConfig()
		cfg.Window, cfg.LeafWeight, cfg.SpillAt = 7, 20, 60
		hash := assumed.BlockHash()
		cfg.AssumeValid = &hash
		result, err := validate(t, params, blocks, cfg)
		if err != nil {
			return err
		}

		return result.UTXOs.Close()
	}
	tip := int32(len(b.blocks))
	for height := int32(bad - 3); height <= tip; height++ {
		err := run(b.blocks, b.blocks[height-1])
		if height >= bad && height <= tip-trustedDepth {
			require.NoError(t, err, height)
			continue
		}
		var rule blockchain.RuleError
		require.ErrorAs(t, err, &rule, height)
		require.Equal(t, blockchain.ErrScriptMalformed, rule.ErrorCode)
	}
	require.Error(t, run(b.blocks, other.blocks[len(other.blocks)-1]))

	// A coin that doesn't exist is an error in any block.
	missing := b.fork(150).mine(1)
	last := *missing.blocks[150]
	missing.blocks = missing.blocks[:150]
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 1}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_TRUE}))
	missing.seal(&last.Header, []*wire.MsgTx{last.Transactions[0], tx})
	missing = missing.fork(151).mine(40)
	err := run(missing.blocks, missing.blocks[160])
	require.Error(t, err)

	// It depends on the merges which check notices it first.
	if !errors.Is(err, coindelta.ErrMissingCoin) {
		require.ErrorContains(t, err, "never created")
	}
}
