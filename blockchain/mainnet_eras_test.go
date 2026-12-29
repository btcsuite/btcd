// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bufio"
	"compress/bzip2"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// readEraFile returns the content of a file in testdata/mainnet_eras.
func readEraFile(t testing.TB, name string) io.Reader {
	f, err := os.Open(filepath.Join("testdata", "mainnet_eras", name))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	return bzip2.NewReader(f)
}

// eraBlock is a real mainnet block with the coins that it spends from earlier
// blocks.
type eraBlock struct {
	block *btcutil.Block
	ctx   *BlockContext
	ops   []wire.OutPoint
	coins []*UtxoEntry
}

// loadEraBlock reads the block that was mined for a height. The median time is
// that of the blocks before it, and flags are the rules at the height.
func loadEraBlock(t testing.TB, height int32, medianTime int64,
	flags txscript.ScriptFlags) *eraBlock {

	raw, err := io.ReadAll(readEraFile(
		t, fmt.Sprintf("%d.block.bz2", height),
	))
	require.NoError(t, err)
	block, err := btcutil.NewBlockFromBytes(raw)
	require.NoError(t, err)
	block.SetHeight(height)

	// No input of these blocks has a relative lock in seconds, so the
	// checks need nothing but the median time from the chain before.
	parent := &blockNode{
		hash: block.MsgBlock().Header.PrevBlock, height: height - 1,
		timestamp: medianTime, workSum: new(big.Int),
	}
	e := &eraBlock{block: block, ctx: &BlockContext{
		node:   newBlockNode(&block.MsgBlock().Header, parent),
		params: &chaincfg.MainNetParams, scriptFlags: flags,
		runScripts: true, scripts: scriptMode{serial: true},
	}}

	inBlock := make(map[[32]byte]bool)
	for _, tx := range block.Transactions() {
		inBlock[*tx.Hash()] = true
	}
	for _, tx := range block.Transactions()[1:] {
		for _, in := range tx.MsgTx().TxIn {
			if !inBlock[in.PreviousOutPoint.Hash] {
				e.ops = append(e.ops, in.PreviousOutPoint)
			}
		}
	}

	lines := bufio.NewScanner(readEraFile(
		t, fmt.Sprintf("%d.coins.bz2", height),
	))
	for lines.Scan() {
		var (
			created  int32
			value    int64
			coinBase int
			script   []byte
		)
		_, err := fmt.Sscanf(lines.Text(), "%d %d %d %x", &created,
			&value, &coinBase, &script)
		require.NoError(t, err)
		e.coins = append(e.coins, NewUtxoEntry(
			wire.NewTxOut(value, script), created, coinBase == 1,
		))
	}
	require.NoError(t, lines.Err())
	require.Len(t, e.coins, len(e.ops))

	return e
}

// view returns the coins of the block, with the amounts that change gives.
func (e *eraBlock) view(change func(i int, value int64) int64) *UtxoViewpoint {
	view := NewUtxoViewpoint()
	for i, c := range e.coins {
		view.Entries()[e.ops[i]] = NewUtxoEntry(
			wire.NewTxOut(change(i, c.Amount()), c.PkScript()),
			c.BlockHeight(), c.IsCoinBase(),
		)
	}

	return view
}

// connect runs the checks that need coins. The function change may alter the
// amount of a coin.
func (e *eraBlock) connect(change func(i int, value int64) int64) (int,
	error) {

	view := e.view(change)
	var spent []SpentTxOut
	err := e.ctx.CheckConnect(e.block, view, &spent)
	if err != nil {
		return len(spent), err
	}

	// The coins that this returns are what the other way to check needs.
	return len(spent), e.ctx.CheckSpent(e.block, spent)
}

// eraFlags are the rules since Taproot.
const eraFlags = txscript.ScriptBip16 | txscript.ScriptVerifyDERSignatures |
	txscript.ScriptVerifyCheckLockTimeVerify |
	txscript.ScriptVerifyCheckSequenceVerify |
	txscript.ScriptVerifyWitness | txscript.ScriptStrictMultiSig |
	txscript.ScriptVerifyTaproot

func unchanged(_ int, value int64) int64 { return value }

// TestMainnetTaprootBlock checks a full mainnet block from 2024 that spends
// legacy, SegWit and Taproot outputs.
func TestMainnetTaprootBlock(t *testing.T) {
	e := loadEraBlock(t, 866342, 1729333777, eraFlags)
	require.Equal(t, "000000000000000000014ce9ba7c6760053c3c82ce6ab43d60af"+
		"b101d3c8f1f1", e.block.Hash().String())
	require.NoError(t, e.ctx.CheckBlock(e.block, NewMedianTime()))

	inputs := 0
	for _, tx := range e.block.Transactions()[1:] {
		inputs += len(tx.MsgTx().TxIn)
	}
	spent, err := e.connect(unchanged)
	require.NoError(t, err)
	require.Equal(t, inputs, spent)

	// The outcome is the same if other goroutines help with the scripts.
	e.ctx.ShareScripts(func(work func()) bool {
		go work()
		return true
	})
	_, err = e.connect(unchanged)
	require.NoError(t, err)

	// Signatures commit to the amounts since SegWit, so the block must fail
	// with one more satoshi in any such coin. That shows that the scripts
	// have run.
	first := make(map[txscript.ScriptClass]int)
	for i, c := range e.coins {
		class := txscript.GetScriptClass(c.PkScript())
		if _, ok := first[class]; !ok {
			first[class] = i
		}
	}
	for _, class := range []txscript.ScriptClass{
		txscript.WitnessV0PubKeyHashTy, txscript.WitnessV0ScriptHashTy,
		txscript.WitnessV1TaprootTy,
	} {
		at, ok := first[class]
		require.True(t, ok, class)
		_, err := e.connect(func(i int, value int64) int64 {
			if i == at {
				value++
			}
			return value
		})
		var rule RuleError
		require.ErrorAs(t, err, &rule, class)
		require.Equal(t, ErrScriptValidation, rule.ErrorCode, class)
	}
}

// TestMainnetInvalidBlock checks a block that a pool mined for height 783,426
// in 2023, and that all nodes rejected. Its signature operations cost 80,003,
// and the limit is 80,000. Most of them only count together with the coins.
func TestMainnetInvalidBlock(t *testing.T) {
	e := loadEraBlock(t, 783426, 1680330299, eraFlags)
	require.Equal(t, "00000000000000000002ec935e245f8ae70fc68cc828f05bf4cf"+
		"a002668599e4", e.block.Hash().String())
	require.NoError(t, e.ctx.CheckBlock(e.block, NewMedianTime()))

	_, err := e.connect(unchanged)
	var rule RuleError
	require.ErrorAs(t, err, &rule)
	require.Equal(t, ErrTooManySigOps, rule.ErrorCode)
	require.ErrorContains(t, err, "got 80003")
}
