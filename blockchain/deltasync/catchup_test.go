// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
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
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// catchUpConfig returns the settings of a pipeline that goes on from the tip of
// a node, with everything small.
func catchUpConfig(t *testing.T, n *node, blocks []*wire.MsgBlock,
	dir string) (Config, *ChainStore) {

	for _, block := range blocks {
		_, err := n.ProcessBlockHeader(
			&block.Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}
	base, err := n.TipCoins()
	require.NoError(t, err)
	t.Cleanup(base.Release)
	archive, err := OpenArchive(filepath.Join(dir, "archive"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	tip := int32(len(blocks))
	store, err := NewChainStore(
		n.BlockChain, tip, archive, blockchain.HandoffConfig{},
	)
	require.NoError(t, err)

	cfg := DefaultConfig()
	cfg.Window, cfg.LeafWeight, cfg.SpillAt = 7, 50, 200
	cfg.Chain, cfg.Archive, cfg.Verified = n.BlockChain, store, store.Verified
	cfg.Restored, cfg.Base = store.Restored, base
	cfg.Joined = store.Joined(2, 10_000)
	cfg.Dir = filepath.Join(dir, "tmp")
	cfg.Tip, cfg.Workers, cfg.CheckpointEvery = tip, 2, 0

	return cfg, store
}

// addInAnyOrder runs blocks through a pipeline in random order, but for the
// ones that it has already.
func addInAnyOrder(p *Pipeline, from int32, blocks []*wire.MsgBlock) error {
	for _, i := range rand.Perm(len(blocks) - int(from)) {
		height := from + int32(i) + 1
		if p.Joined(height) {
			continue
		}
		block := btcutil.NewBlock(blocks[height-1])
		block.SetHeight(height)
		err := p.CheckBlock(height, block)
		if err == nil {
			err = p.AddBlock(height, block)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

// catchUp brings a node with a coin store from its tip to the last block with a
// pipeline. BeforeFinish may be nil.
func catchUp(t *testing.T, n *node, blocks []*wire.MsgBlock,
	beforeFinish func()) error {

	from := n.BestSnapshot().Height
	cfg, store := catchUpConfig(t, n, blocks, t.TempDir())
	defer func() { _ = store.Abort() }()
	p, err := New(cfg)
	require.NoError(t, err)
	if err := addInAnyOrder(p, from, blocks); err != nil {
		p.Stop()
		_, waitErr := p.Wait()
		if waitErr != nil && !errors.Is(waitErr, coindelta.ErrStopped) {
			return waitErr
		}
		return err
	}
	result, err := p.Wait()
	if err != nil {
		return err
	}
	defer func() { require.NoError(t, result.UTXOs.Close()) }()
	require.EqualValues(t, len(blocks)-int(from), result.Stats.Verified)
	if beforeFinish != nil {
		beforeFinish()
	}

	return store.Finish()
}

// TestCatchUp goes on from several heights with a pipeline, and checks that the
// node can't be told apart by its coins from one that connected every block, also
// after later blocks and a reorganization that undoes some of the new ones.
func TestCatchUp(t *testing.T) {
	const tip = 320
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 0))
	main := (&branch{rng: rng}).mine(tip)
	longer := main.fork(tip).mine(20)

	// This one starts below the tip that the pipeline goes to, so the blocks
	// after its fork are disconnected, whose coins were never in the memory of
	// the store.
	fork := main.fork(tip - 40).mine(80)

	nodes := func(b *branch) *node {
		n := openNode(t, filepath.Join(t.TempDir(), "want"))
		n.process(t, b.blocks)
		return n
	}
	for _, from := range []int{1, 2, 100, 250, tip - 1, 1 + rng.IntN(tip-1)} {
		t.Run(fmt.Sprint(from), func(t *testing.T) {
			dir := t.TempDir()
			n := openCoins(t, dir, false, nil)
			n.process(t, main.blocks[:from])
			require.NoError(t, catchUp(t, n, main.blocks, nil))
			require.EqualValues(t, tip, n.BestSnapshot().Height)

			n.process(t, longer.blocks[tip:])
			requireCoins(t, nodes(longer), n)
			n = openCoins(t, dir, false, nil)
			n.process(t, fork.blocks[tip-40:])
			requireCoins(t, nodes(fork), n)
		})
	}
}

// TestCatchUpInterrupted kills a node at every write of the database during a
// catch-up, and also leaves the coin store behind the database, which is what a
// crash between the two leaves.
func TestCatchUpInterrupted(t *testing.T) {
	const (
		from = 150
		tip  = 220
	)
	main := (&branch{rng: rand.New(rand.NewPCG(5, 6))}).mine(tip)
	want := openNode(t, filepath.Join(t.TempDir(), "want"))
	want.process(t, main.blocks)

	const many = 1 << 30
	start := func(t *testing.T) (string, *node, *crashingDB) {
		dir := t.TempDir()
		crash := &crashingDB{left: many}
		n := openCoins(t, dir, false, crash)
		n.process(t, main.blocks[:from])

		// A copy of the directory only has what is flushed.
		require.NoError(t, n.db.(database.Flusher).Flush())

		return dir, n, crash
	}
	copied := func(t *testing.T, path string) string {
		to := filepath.Join(t.TempDir(), "copy")
		require.NoError(t, os.CopyFS(to, os.DirFS(path)))
		return to
	}

	t.Run("behind", func(t *testing.T) {
		dir, n, _ := start(t)
		require.NoError(t, n.FlushUtxoCache(blockchain.FlushRequired))
		var old string
		require.NoError(t, catchUp(t, n, main.blocks, func() {
			old = copied(t, filepath.Join(dir, "coins"))
		}))
		require.NoError(t, n.Close())
		require.NoError(t, n.db.Close())
		require.NoError(t, os.RemoveAll(filepath.Join(dir, "coins")))
		require.NoError(t, os.Rename(old, filepath.Join(dir, "coins")))

		n = openCoins(t, dir, false, nil)
		require.EqualValues(t, tip, n.BestSnapshot().Height)
		requireCoins(t, want, n)
	})

	// Count the writes.
	_, n, crash := start(t)
	before := crash.left
	require.NoError(t, catchUp(t, n, main.blocks, nil))
	total := before - crash.left
	require.Positive(t, total)

	var crashed int
	for point := range total {
		t.Run(fmt.Sprint(point), func(t *testing.T) {
			dir, n, crash := start(t)
			crash.left = point

			// How many writes there are depends on how many blocks
			// share one.
			err := catchUp(t, n, main.blocks, nil)
			if err == nil {
				requireCoins(t, want, n)
				return
			}
			require.ErrorIs(t, err, errCrash)
			crashed++

			// The process is killed, and started again.
			r := openCoins(t, copied(t, dir), true, nil)
			require.EqualValues(t, from, r.BestSnapshot().Height)
			require.NoError(t, catchUp(t, r, main.blocks, nil))
			requireCoins(t, want, r)

			// Or connects the blocks one by one instead.
			r = openCoins(t, copied(t, dir), false, nil)
			r.process(t, main.blocks)
			requireCoins(t, want, r)
		})
	}
	require.Greater(t, crashed, total/2)
}

// TestCatchUpResume stops a pipeline that has a base after half of the blocks,
// and goes on with another one.
func TestCatchUpResume(t *testing.T) {
	const (
		from = 60
		tip  = 320
	)
	main := (&branch{rng: rand.New(rand.NewPCG(7, 8))}).mine(tip)
	want := openNode(t, filepath.Join(t.TempDir(), "want"))
	want.process(t, main.blocks)

	root := t.TempDir()
	dir := t.TempDir()
	n := openCoins(t, root, false, nil)
	n.process(t, main.blocks[:from])
	cfg, store := catchUpConfig(t, n, main.blocks, dir)
	cfg.CheckpointEvery = time.Millisecond
	p, err := New(cfg)
	require.NoError(t, err)
	// The first blocks come in order, so that they merge into deltas that
	// are kept on disk.
	for height := int32(from + 1); height <= from+(tip-from)*2/3; height++ {
		block := btcutil.NewBlock(main.blocks[height-1])
		block.SetHeight(height)
		require.NoError(t, p.AddBlock(height, block))
	}
	p.Stop()
	_, err = p.Wait()
	require.ErrorIs(t, err, coindelta.ErrStopped)
	require.NoError(t, store.Abort())

	cfg2, store := catchUpConfig(t, n, main.blocks, dir)
	cfg2.CheckpointEvery = time.Millisecond
	p, err = New(cfg2)
	require.NoError(t, err)
	require.NoError(t, p.Discarded())
	require.Positive(t, p.Stats().Joined)
	require.NoError(t, addInAnyOrder(p, from, main.blocks))
	result, err := p.Wait()
	require.NoError(t, err)
	require.NoError(t, store.Finish())
	require.NoError(t, result.UTXOs.Close())
	requireCoins(t, want, n)
}

// TestCatchUpRefuses checks the chains that a handoff must not be made for.
func TestCatchUpRefuses(t *testing.T) {
	main := (&branch{rng: rand.New(rand.NewPCG(9, 9))}).mine(60)
	other := main.fork(10).mine(60)
	headers := func(n *node, b *branch) {
		for _, block := range b.blocks {
			_, err := n.ProcessBlockHeader(
				&block.Header, blockchain.BFNone, false,
			)
			require.NoError(t, err)
		}
	}

	plain := openNode(t, filepath.Join(t.TempDir(), "plain"))
	plain.process(t, main.blocks[:20])
	headers(plain, main)
	_, err := plain.TipCoins()
	require.ErrorIs(t, err, blockchain.ErrNoCoinStore)
	_, err = plain.NewHandoff(60, blockchain.HandoffConfig{})
	require.ErrorIs(t, err, blockchain.ErrNoCoinStore)

	n := openCoins(t, t.TempDir(), false, nil)
	n.process(t, main.blocks[:20])
	headers(n, main)
	_, err = n.NewHandoff(20, blockchain.HandoffConfig{})
	require.ErrorContains(t, err, "is not after")
	_, err = n.NewHandoff(60, blockchain.HandoffConfig{PruneTarget: 1})
	require.ErrorContains(t, err, "from the genesis block")

	// The headers of the other branch take over.
	headers(n, other)
	_, err = n.NewHandoff(70, blockchain.HandoffConfig{})
	require.ErrorContains(t, err, "is not after")
}

// TestCatchUpStale has a node whose last blocks are not part of the best header
// chain any more.
func TestCatchUpStale(t *testing.T) {
	main := (&branch{rng: rand.New(rand.NewPCG(11, 12))}).mine(200)
	stale := main.fork(120).mine(5)
	want := openNode(t, filepath.Join(t.TempDir(), "want"))
	want.process(t, main.blocks)

	n := openCoins(t, t.TempDir(), false, nil)
	n.process(t, stale.blocks)
	removed, err := n.DisconnectStale()
	require.NoError(t, err)
	require.Zero(t, removed)
	for _, block := range main.blocks {
		_, err := n.ProcessBlockHeader(
			&block.Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}
	removed, err = n.DisconnectStale()
	require.NoError(t, err)
	require.Equal(t, 5, removed)
	require.NoError(t, catchUp(t, n, main.blocks, nil))
	requireCoins(t, want, n)
}

// TestCatchUpInvalid breaks what only a pipeline with a base can get wrong: the
// coins of the base.
func TestCatchUpInvalid(t *testing.T) {
	const from = 200
	main := (&branch{rng: rand.New(rand.NewPCG(13, 14))}).mine(from)

	// Two coins of the base that are mature and unspent, and one that is
	// spent.
	var unspent []testCoin
	for _, c := range main.coins {
		if c.mature <= from && c.value > 0 {
			unspent = append(unspent, c)
		}
	}
	require.NotEmpty(t, unspent)
	var spent wire.OutPoint
	for _, block := range main.blocks {
		for _, tx := range block.Transactions[1:] {
			spent = tx.TxIn[0].PreviousOutPoint
		}
	}
	spend := func(op wire.OutPoint, sig []byte, value int64) *wire.MsgTx {
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&op, sig, nil))
		tx.AddTxOut(wire.NewTxOut(value, []byte{txscript.OP_TRUE}))
		return tx
	}

	// with returns the chain with one more block for each list of
	// transactions.
	with := func(blocks ...[]*wire.MsgTx) []*wire.MsgBlock {
		b := main.fork(from)
		for _, txs := range blocks {
			b.mine(1)
			last := *b.blocks[len(b.blocks)-1]
			b.blocks = b.blocks[:len(b.blocks)-1]
			b.seal(&last.Header, append(
				[]*wire.MsgTx{last.Transactions[0]}, txs...,
			))
		}
		return b.blocks
	}
	coin := unspent[0]
	good := spend(coin.op, coin.sig, coin.value)
	again := spend(coin.op, coin.sig, coin.value-1)

	for _, test := range []struct {
		name   string
		blocks []*wire.MsgBlock
		want   error
	}{
		{"valid", with([]*wire.MsgTx{good}), nil},
		{"spent before", with([]*wire.MsgTx{
			spend(spent, nil, 0),
		}), errNeverCreated},
		{"unknown", with([]*wire.MsgTx{
			spend(wire.OutPoint{Hash: chainhash.Hash{1}}, nil, 0),
		}), errNeverCreated},
		{"twice in a block", with([]*wire.MsgTx{good, again}),
			coindelta.ErrDoubleSpend},
		{"twice", with(
			[]*wire.MsgTx{good}, nil, []*wire.MsgTx{again},
		), coindelta.ErrDoubleSpend},
	} {
		t.Run(test.name, func(t *testing.T) {
			n := openCoins(t, t.TempDir(), false, nil)
			n.process(t, main.blocks)
			err := catchUp(t, n, test.blocks, nil)
			if test.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, test.want)

			// The node is where it was.
			require.EqualValues(t, from, n.BestSnapshot().Height)
			n.process(t, main.fork(from).mine(3).blocks)
		})
	}
}

// TestCatchUpRepeatedCoinBase repeats a coinbase of the base, which the merges
// can't see. No valid block of regtest can, since all of them start with their
// height, so this one skips the checks that come before AddBlock.
func TestCatchUpRepeatedCoinBase(t *testing.T) {
	const from = 50
	main := (&branch{rng: rand.New(rand.NewPCG(15, 16))}).mine(from)
	repeated := main.fork(from)
	repeated.mine(1)
	last := *repeated.blocks[from]
	repeated.blocks = repeated.blocks[:from]
	repeated.seal(&last.Header, []*wire.MsgTx{main.blocks[0].Transactions[0]})

	n := openCoins(t, t.TempDir(), false, nil)
	n.process(t, main.blocks)
	cfg, store := catchUpConfig(t, n, repeated.blocks, t.TempDir())
	defer func() { require.NoError(t, store.Abort()) }()
	p, err := New(cfg)
	require.NoError(t, err)
	block := btcutil.NewBlock(repeated.blocks[from])
	block.SetHeight(from + 1)
	require.ErrorIs(t, p.AddBlock(from+1, block), ErrRepeatedCoinBase)
	_, err = p.Wait()
	require.ErrorIs(t, err, ErrRepeatedCoinBase)
}

// TestCatchUpFullBlocks takes the verdicts of the consensus tests of btcd, with
// the pipeline going on from a height below the block in question.
func TestCatchUpFullBlocks(t *testing.T) {
	groups, err := fullblocktests.Generate(false)
	require.NoError(t, err)
	params := &chaincfg.RegressionNetParams
	blocks := map[chainhash.Hash]*wire.MsgBlock{
		*params.GenesisHash: params.GenesisBlock,
	}
	branchTo := func(block *wire.MsgBlock) []*wire.MsgBlock {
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

	// connect processes as many blocks as the chain takes as its best ones,
	// but not more than a limit.
	connect := func(n *node, path []*wire.MsgBlock, limit int) int {
		for i, block := range path[:limit] {
			main, _, err := n.ProcessBlock(
				btcutil.NewBlock(block), blockchain.BFNone,
			)
			if err != nil || !main {
				return i
			}
		}

		return limit
	}

	var tested int
	named := make(map[string]*wire.MsgBlock)
	invalid := make(map[chainhash.Hash]bool)
	for _, group := range groups {
		for _, instance := range group {
			switch e := instance.(type) {
			case fullblocktests.AcceptedBlock:
				hash := e.Block.BlockHash()
				blocks[hash] = e.Block
				named[e.Name] = e.Block
				delete(invalid, hash)

			case fullblocktests.RejectedBlock:
				hash := e.Block.BlockHash()
				bad := e.Block
				if e.Name == "b12" {
					blocks[hash] = e.Block
					bad = named["b14"]
				}
				path := branchTo(bad)
				require.NotNil(t, path, e.Name)
				orphaned := invalid[e.Block.Header.PrevBlock]
				if blocks[hash] == nil {
					blocks[hash] = e.Block
					invalid[hash] = true
				}
				if len(path) < 2 {
					continue
				}
				count := openNode(t, filepath.Join(t.TempDir(), "c"))
				valid := connect(count, path, len(path)-1)

				// A block whose header is refused never gets to a
				// pipeline.
				if valid < 1 || !takesHeaders(count, path) {
					continue
				}
				require.NoError(t, count.db.Close())

				// Right below the invalid block, and somewhere
				// further down.
				for _, from := range []int{valid, 1 + rand.IntN(valid)} {
					n := openCoins(t, t.TempDir(), false, nil)
					require.Equal(t, from, connect(n, path, from))
					err := catchUp(t, n, path, nil)
					tested++
					requireRejected(
						t, err, e.RejectCode, orphaned,
						fmt.Sprintf("%s from %d", e.Name,
							from),
					)
					require.EqualValues(t, from,
						n.BestSnapshot().Height)
					require.NoError(t, n.Close())
					require.NoError(t, n.db.Close())
				}
			}
		}
	}
	require.Greater(t, tested, 40)
	t.Logf("%d catch-ups to invalid blocks", tested)
}

// takesHeaders returns whether a node accepts the headers of all blocks.
func takesHeaders(n *node, path []*wire.MsgBlock) bool {
	for _, block := range path {
		_, err := n.ProcessBlockHeader(
			&block.Header, blockchain.BFNone, false,
		)
		if err != nil {
			return false
		}
	}

	return true
}

// requireRejected checks the error of a pipeline against the one that the
// consensus tests expect.
func requireRejected(t *testing.T, err error, code blockchain.ErrorCode,
	orphaned bool, name string) {

	t.Helper()
	require.Error(t, err, name)

	// Unknown and overwritten coins are found by the join, which has errors
	// of its own.
	var rule blockchain.RuleError
	switch {
	case orphaned, code == blockchain.ErrMissingTxOut:

	case code == blockchain.ErrOverwriteTx:
		// A repeated transaction spends what the first one has spent.
		// The merges see that, or find the first one if it is new too.
		if !errors.Is(err, errNeverCreated) {
			require.ErrorIs(t, err, coindelta.ErrDuplicateCreate,
				name)
		}

	default:
		require.ErrorAs(t, err, &rule, name)
		require.Equal(t, code, rule.ErrorCode, "%s: %v", name, err)
	}
}
