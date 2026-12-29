// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// branch is a chain of blocks with the coins that its next block can spend.
type branch struct {
	rng    *rand.Rand
	blocks []*wire.MsgBlock
	coins  []testCoin

	// addrs is whether transactions also pay to addresses.
	addrs bool
}

type testCoin struct {
	op     wire.OutPoint
	value  int64
	mature int
	sig    []byte
}

// testAddrs is the number of addresses that blocks pay to.
const testAddrs = 16

// testAddr returns an address that anyone can spend from, and what is needed for that.
func testAddr(i int) (address.Address, []byte) {
	redeem := []byte{txscript.OP_1 + byte(i)}
	addr, _ := address.NewAddressScriptHash(
		redeem, &chaincfg.RegressionNetParams,
	)

	return addr, []byte{txscript.OP_DATA_1, redeem[0]}
}

// spendable returns the signature script for an output, if anyone can spend it.
func spendable(script []byte) ([]byte, bool) {
	if bytes.Equal(script, []byte{txscript.OP_TRUE}) {
		return nil, true
	}
	if len(script) != 23 {
		return nil, false
	}
	for i := range testAddrs {
		addr, sig := testAddr(i)
		if bytes.Equal(script[2:22], addr.ScriptAddress()) {
			return sig, true
		}
	}

	return nil, false
}

// fork returns a branch that shares the first blocks with b.
func (b *branch) fork(height int) *branch {
	f := &branch{rng: b.rng, addrs: b.addrs}
	for _, block := range b.blocks[:height] {
		f.append(block)
	}

	return f
}

// append adds a block and updates the coins.
func (b *branch) append(block *wire.MsgBlock) {
	b.blocks = append(b.blocks, block)
	for i, tx := range block.Transactions {
		mature := 0
		if i == 0 {
			mature = len(b.blocks) + 100
		}
		b.apply(tx, mature)
	}
}

// apply updates the coins with a transaction.
func (b *branch) apply(tx *wire.MsgTx, mature int) {
	b.coins = slices.DeleteFunc(b.coins, func(c testCoin) bool {
		return slices.ContainsFunc(tx.TxIn, func(in *wire.TxIn) bool {
			return in.PreviousOutPoint == c.op
		})
	})
	for i, out := range tx.TxOut {
		if sig, ok := spendable(out.PkScript); ok {
			b.coins = append(b.coins, testCoin{
				wire.OutPoint{Hash: tx.TxHash(), Index: uint32(i)},
				out.Value, mature, sig,
			})
		}
	}
}

// spendBadly adds a block that is valid but for a script that fails.
func (b *branch) spendBadly() *branch {
	var bad *wire.MsgTx
	for _, block := range b.blocks {
		for _, tx := range block.Transactions[1:] {
			if len(tx.TxOut[3].PkScript) == 0 {
				bad = wire.NewMsgTx(1)
				bad.AddTxIn(wire.NewTxIn(&wire.OutPoint{
					Hash: tx.TxHash(), Index: 3,
				}, nil, nil))
				bad.AddTxOut(wire.NewTxOut(0, []byte{
					txscript.OP_TRUE,
				}))
			}
		}
	}
	b.mine(1)
	last := *b.blocks[len(b.blocks)-1]
	b.blocks = b.blocks[:len(b.blocks)-1]
	b.seal(&last.Header, []*wire.MsgTx{last.Transactions[0], bad})

	return b
}

// seal adds a block with the version, parent and time of the header.
func (b *branch) seal(header *wire.BlockHeader, txs []*wire.MsgTx) {
	params := &chaincfg.RegressionNetParams
	utxs := make([]*btcutil.Tx, len(txs))
	for i, tx := range txs {
		utxs[i] = btcutil.NewTx(tx)
	}
	block := &wire.MsgBlock{Header: *header, Transactions: txs}
	block.Header.MerkleRoot = blockchain.CalcMerkleRoot(utxs, false)
	block.Header.Bits = params.PowLimitBits
	for blockchain.CheckProofOfWork(btcutil.NewBlock(block),
		params.PowLimit) != nil {

		block.Header.Nonce++
	}
	b.append(block)
}

// mine adds n random blocks. Some of their transactions spend outputs of the
// same block, and some outputs can't be spent, each for another reason.
func (b *branch) mine(n int) *branch {
	params := &chaincfg.RegressionNetParams
	for range n {
		height := len(b.blocks) + 1
		prev, wait := params.GenesisBlock.Header, 1000*24*time.Hour
		if height > 1 {
			prev, wait = b.blocks[height-2].Header, time.Minute
		}
		script, _ := txscript.NewScriptBuilder().AddInt64(int64(height)).
			AddInt64(b.rng.Int64()).Script()
		coinbase := wire.NewMsgTx(1)
		coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{
			Index: wire.MaxPrevOutIndex,
		}, script, nil))
		coinbase.AddTxOut(wire.NewTxOut(
			blockchain.CalcBlockSubsidy(int32(height), params),
			[]byte{txscript.OP_TRUE},
		))
		txs := []*wire.MsgTx{coinbase}

		state := &branch{rng: b.rng, coins: slices.Clone(b.coins)}
		for range b.rng.IntN(6) {
			var usable []testCoin
			for _, c := range state.coins {
				if c.mature <= height {
					usable = append(usable, c)
				}
			}
			if len(usable) == 0 {
				break
			}
			tx, value := wire.NewMsgTx(1), int64(0)
			for _, i := range b.rng.Perm(len(usable))[:min(
				len(usable), 1+b.rng.IntN(3),
			)] {
				tx.AddTxIn(wire.NewTxIn(
					&usable[i].op, usable[i].sig, nil,
				))
				value += usable[i].value
			}
			for range 3 {
				tx.AddTxOut(wire.NewTxOut(
					value/4, []byte{txscript.OP_TRUE},
				))
			}
			tx.AddTxOut(wire.NewTxOut(0, [][]byte{
				{txscript.OP_RETURN, txscript.OP_1},
				{txscript.OP_DATA_20, 1},
				{},
			}[b.rng.IntN(3)]))
			if b.addrs {
				addr, _ := testAddr(b.rng.IntN(testAddrs))
				script, _ := txscript.PayToAddrScript(addr)
				tx.AddTxOut(wire.NewTxOut(value/4, script))
			}
			state.apply(tx, 0)
			txs = append(txs, tx)
		}

		b.seal(&wire.BlockHeader{
			Version: 0x20000000, PrevBlock: prev.BlockHash(),
			Timestamp: prev.Timestamp.Add(wait),
		}, txs)
	}

	return b
}

// node is a chain with its database.
type node struct {
	*blockchain.BlockChain
	db   database.DB
	path string

	// resume is the option ResumeHandoff.
	resume bool

	// spendFiles is the option SpendFiles.
	spendFiles bool

	// config is for handOver. If it prunes, handOver goes on from its last
	// checkpoint.
	config blockchain.HandoffConfig

	// release is called by handOver instead of Release, if it is set.
	release func(store *ChainStore, done func(int32) bool) error
}

func openNode(t *testing.T, path string) *node {
	return openNodeWith(t, path, false)
}

func openNodeWith(t *testing.T, path string, resume bool) *node {
	params := chaincfg.RegressionNetParams
	db, err := database.Open("ffldb", path, params.Net)
	var dbErr database.Error
	if errors.As(err, &dbErr) && dbErr.ErrorCode == database.ErrDbDoesNotExist {
		db, err = database.Create("ffldb", path, params.Net)
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	n := &node{db: db, path: path, resume: resume}
	n.load(t, db)

	return n
}

// copyDatabase copies the directory of a database that may be open. The database
// writes and removes files in the background, and a copy made meanwhile can lack
// a table that another of its files already lists, so it is copied again until
// nothing changed under it.
func copyDatabase(t *testing.T, to, from string) {
	t.Helper()
	list := func() (string, error) {
		var b strings.Builder
		err := filepath.WalkDir(from, func(path string, d fs.DirEntry,
			err error) error {

			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			fmt.Fprintln(&b, path, info.Size(), info.ModTime())

			return nil
		})

		return b.String(), err
	}
	require.Eventually(t, func() bool {
		require.NoError(t, os.RemoveAll(to))
		before, err := list()
		if err == nil {
			err = os.CopyFS(to, os.DirFS(from))
		}
		var after string
		if err == nil {
			after, err = list()
		}
		if err != nil {
			// A file was removed while it was looked at.
			require.ErrorIs(t, err, fs.ErrNotExist)
			return false
		}

		return before == after
	}, time.Minute, time.Millisecond)
}

// load opens the chain through a wrapper of the database.
func (n *node) load(t *testing.T, db database.DB) {
	require.NoError(t, n.loadPruned(db, 0))
}

// loadPruned hides BulkLoad, so the chain only writes in transactions.
func (n *node) loadPruned(db database.DB, target uint64) error {
	params := ownDeployments(chaincfg.RegressionNetParams)
	chain, err := blockchain.New(&blockchain.Config{
		DB: struct{ database.DB }{db}, ChainParams: &params,
		Prune: target, ResumeHandoff: n.resume,
		SpendFiles: n.spendFiles,
		TimeSource: blockchain.NewMedianTime(),
		SigCache:   txscript.NewSigCache(1000),
	})
	if err != nil {
		return err
	}
	n.BlockChain = chain

	return nil
}

func (n *node) reopen(t *testing.T) *node {
	require.NoError(t, n.db.Close())
	return openNode(t, n.path)
}

// process connects blocks one by one, and skips those that are known.
func (n *node) process(t *testing.T, blocks []*wire.MsgBlock) {
	for _, block := range blocks {
		hash := block.BlockHash()
		if have, err := n.HaveBlock(&hash); err == nil && have {
			continue
		}
		_, orphan, err := n.ProcessBlock(
			btcutil.NewBlock(block), blockchain.BFNone,
		)
		require.NoError(t, err)
		require.False(t, orphan)
	}
}

// dump returns everything in the database but the location of the blocks. It doesn't
// tell whether spent outputs are in a file.
func (n *node) dump(t *testing.T) map[string]string {
	require.NoError(t, n.FlushUtxoCache(blockchain.FlushRequired))
	rows := make(map[string]string)
	err := n.db.View(func(tx database.Tx) error {
		var walk func(string, database.Bucket) error
		walk = func(path string, b database.Bucket) error {
			err := b.ForEach(func(k, v []byte) error {
				if path != "" || !strings.HasPrefix(
					string(k), "ffldb-") {

					rows[fmt.Sprintf("%s/%x", path, k)] =
						fmt.Sprintf("%x", v)
				}
				if path != "/spendjournalfiles" {
					return nil
				}
				delete(rows, fmt.Sprintf("%s/%x", path, k))
				v, err := tx.(database.FileValues).GetFromFile(b, k)
				rows[fmt.Sprintf("/spendjournal/%x", k)] =
					fmt.Sprintf("%x", v)

				return err
			})
			if err != nil {
				return err
			}
			return b.ForEachBucket(func(k []byte) error {
				if strings.HasPrefix(string(k), "ffldb-") {
					return nil
				}
				return walk(path+"/"+string(k), b.Bucket(k))
			})
		}

		return walk("", tx.Metadata())
	})
	require.NoError(t, err)

	return rows
}

// requireSame checks that two nodes can't be told apart.
func requireSame(t *testing.T, want, got *node) {
	t.Helper()
	require.Equal(t, want.BestSnapshot(), got.BestSnapshot())
	require.ElementsMatch(t, want.ChainTips(), got.ChainTips())
	require.Equal(t, want.dump(t), got.dump(t))
	for h := range want.BestSnapshot().Height + 1 {
		a, err := want.BlockByHeight(h)
		require.NoError(t, err)
		b, err := got.BlockByHeight(h)
		require.NoError(t, err)
		rawA, err := a.Bytes()
		require.NoError(t, err)
		rawB, err := b.Bytes()
		require.NoError(t, err)
		require.Equal(t, rawA, rawB)
	}
}

// order returns the order in which handOver adds blocks. It is random, but if the
// node prunes, no block comes much too early.
func (n *node) order(blocks int) []int {
	order := rand.Perm(blocks)
	if n.config.PruneTarget > 0 {
		slices.SortStableFunc(order, func(a, b int) int {
			return a/40 - b/40
		})
	}

	return order
}

// handOver syncs a node to the last block with a pipeline.
func handOver(t *testing.T, n *node, blocks []*wire.MsgBlock, dir string) error {
	for _, block := range blocks {
		_, err := n.ProcessBlockHeader(
			&block.Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}
	archive, err := OpenArchive(filepath.Join(dir, "archive"))
	require.NoError(t, err)
	defer func() { require.NoError(t, archive.Close()) }()

	// Some blocks have been synced before, without a chain to hand over.
	for i, block := range blocks {
		hash := block.BlockHash()
		if i%3 == 0 && !archive.Has(int32(i+1), &hash) {
			raw, err := btcutil.NewBlock(block).Bytes()
			require.NoError(t, err)
			require.NoError(t, archive.Put(int32(i+1), raw))
		}
	}
	tip := int32(len(blocks))
	store, err := NewChainStore(n.BlockChain, tip, archive, n.config)
	require.NoError(t, err)
	defer func() { _ = store.Abort() }()

	cfg := DefaultConfig()
	cfg.Window, cfg.LeafWeight, cfg.SpillAt = 7, 50, 200
	cfg.Chain, cfg.Archive, cfg.Verified = n.BlockChain, store, store.Verified

	// The wrapped databases have no Flush.
	cfg.CheckpointEvery = 0
	if n.config.PruneTarget > 0 {
		cfg.CheckpointEvery = time.Millisecond
		cfg.Restored, cfg.Release = store.Restored, store.Release
		if n.release != nil {
			cfg.Release = func(done func(int32) bool) error {
				return n.release(store, done)
			}
		}
	}

	// Little memory makes it read the coins several times.
	cfg.Joined = store.Joined(2, 10_000)
	cfg.Dir = filepath.Join(dir, "tmp")
	cfg.Tip, cfg.Workers = tip, 2
	p, err := New(cfg)
	require.NoError(t, err)
	for _, i := range n.order(len(blocks)) {
		if p.Joined(int32(i + 1)) {
			continue
		}
		block := btcutil.NewBlock(blocks[i])
		block.SetHeight(int32(i + 1))
		require.NoError(t, p.CheckBlock(int32(i+1), block))
		if err := p.AddBlock(int32(i+1), block); err != nil {
			p.Stop()
			_, _ = p.Wait()
			return err
		}
	}
	result, err := p.Wait()
	if err != nil {
		return err
	}
	defer func() { require.NoError(t, result.UTXOs.Close()) }()

	// The chain must not move on its own until the handoff is over.
	_, _, err = n.ProcessBlock(
		btcutil.NewBlock(blocks[0]), blockchain.BFNone,
	)
	require.Error(t, err)
	require.Error(t, n.FlushUtxoCache(blockchain.FlushRequired))
	hash := blocks[0].BlockHash()
	require.ErrorContains(t, n.InvalidateBlock(&hash), "in progress")
	require.ErrorContains(t, n.ReconsiderBlock(&hash), "in progress")

	return store.Finish()
}

// TestHandoff checks that a chain which was handed over has the same database as
// one that connected every block, and that it stays the same through later
// blocks and reorganizations, of which some go below the handoff.
func TestHandoff(t *testing.T) {
	t.Parallel()
	const tip = 420
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 0))
	main := (&branch{rng: rng}).mine(tip)

	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			dir := t.TempDir()
			want := openNode(t, filepath.Join(dir, "want"))
			got := openNode(t, filepath.Join(dir, "got"))
			require.NoError(t, handOver(t, got, main.blocks, dir))
			var coinsAt []byte
			require.NoError(t, got.db.View(func(tx database.Tx) error {
				coinsAt = bytes.Clone(tx.Metadata().Get(
					[]byte("utxostateconsistency")))
				return nil
			}))
			hash := main.blocks[tip-1].BlockHash()
			require.Equal(t, hash[:], coinsAt)
			want.process(t, main.blocks)
			requireSame(t, want, got)
			if restart {
				got = got.reopen(t)
				requireSame(t, want, got)
			}

			// Go on, fork off below the handoff, return to the first
			// branch, and at last fork off just at the handoff.
			longer := main.fork(tip).mine(5)
			below := main.fork(tip - 30).mine(40)
			back := longer.fork(tip + 5).mine(10)
			at := main.fork(tip).mine(20)
			for _, b := range []*branch{longer, below, back, at} {
				want.process(t, b.blocks)
				got.process(t, b.blocks)
				require.Equal(t,
					b.blocks[len(b.blocks)-1].BlockHash(),
					got.BestSnapshot().Hash)
				requireSame(t, want, got)
			}
			requireSame(t, want.reopen(t), got.reopen(t))
		})
	}
}

// errCrash is the error of all transactions after a crash.
var errCrash = errors.New("crash")

// crashingDB fails all writes after a number of them, or the ones that move the
// chain if the number is negative.
type crashingDB struct {
	database.DB
	mu   sync.Mutex
	left int

	// If records isn't zero, it fails all writes after that many ones that
	// record the progress of LoadCoins.
	records int
}

// step counts a write.
func (c *crashingDB) step() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.left == 0 {
		return errCrash
	}
	c.left--

	return nil
}

func (c *crashingDB) Update(fn func(database.Tx) error) error {
	return c.DB.Update(func(tx database.Tx) error {
		before := bytes.Clone(tx.Metadata().Get([]byte("chainstate")))
		record := bytes.Clone(tx.Metadata().Get([]byte("handoffcoins")))
		if err := fn(tx); err != nil {
			return err
		}
		moved := !bytes.Equal(before,
			tx.Metadata().Get([]byte("chainstate")))
		recorded := tx.Metadata().Get([]byte("handoffcoins")) != nil
		c.mu.Lock()
		commit := c.left < 0 && moved
		c.mu.Unlock()
		if commit {
			return errCrash
		}
		if err := c.step(); err != nil {
			return err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if recorded && !bytes.Equal(record, tx.Metadata().Get(
			[]byte("handoffcoins"))) && c.records > 0 {

			if c.records--; c.records == 0 {
				c.left = 0
			}
		}

		return nil
	})
}

// TestHandoffCrash ends the handoff after each of its last transactions, and
// after some of the earlier ones. Whatever is left must be a chain at the
// genesis block that can sync in either way.
func TestHandoffCrash(t *testing.T) {
	t.Parallel()
	const tip = 300
	rng := rand.New(rand.NewPCG(1, 2))
	main := (&branch{rng: rng}).mine(tip)
	fork := main.fork(tip - 3).mine(5)
	dir := t.TempDir()
	want := openNode(t, filepath.Join(dir, "want"))
	want.process(t, main.blocks)
	mainOnly := want.dump(t)
	want.process(t, fork.blocks)

	// Count the transactions.
	const many = 1 << 30
	n := openNode(t, filepath.Join(dir, "count"))
	counter := &crashingDB{DB: n.db, left: many}
	n.load(t, counter)
	start := counter.left
	require.NoError(t, handOver(t, n, main.blocks, t.TempDir()))
	total := start - counter.left
	require.Equal(t, mainOnly, n.dump(t))

	// Coins has the UTXO set of a dump.
	coins := func(rows map[string]string) map[string]string {
		found := make(map[string]string)
		for k, v := range rows {
			if strings.HasPrefix(k, "/utxosetv2/") {
				found[k] = v
			}
		}
		return found
	}
	forked := openNode(t, filepath.Join(dir, "forked"))
	forked.process(t, fork.blocks)
	forkOnly := coins(forked.dump(t))

	resumed := 0
	points := []int{-1, 0, 1, 2}
	for i := 3; i < total; i += 1 + rng.IntN(total/15) {
		points = append(points, i)
	}
	for i := total - 5; i < total; i++ {
		points = append(points, i)
	}

	// Those from many on end after a number of records.
	points = append(points, many+1, many+2, many+7, many+15, many+30)
	for _, point := range points {
		t.Run(fmt.Sprint(point), func(t *testing.T) {
			dir := t.TempDir()
			n := openNode(t, filepath.Join(dir, "db"))
			crashing := &crashingDB{DB: n.db, left: many}
			n.load(t, crashing)
			crashing.left = point
			crashing.records = max(0, point-many)
			err := handOver(t, n, main.blocks, dir)

			// Writes are grouped, so there may be fewer this time.
			if err == nil && point > 0 {
				crashing.mu.Lock()
				crashing.left = many
				crashing.mu.Unlock()
				require.Equal(t, mainOnly, n.dump(t))
				return
			}
			require.ErrorIs(t, err, errCrash)

			// The next handoff may go on with the coins that are
			// there, or need others.
			require.NoError(t, n.db.Close())
			for i, next := range []*branch{main, fork} {
				path := filepath.Join(dir, fmt.Sprint("resume", i))
				require.NoError(t, os.CopyFS(path,
					os.DirFS(n.path)))
				r := openNodeWith(t, path, true)
				require.NoError(t, r.db.View(func(
					tx database.Tx) error {

					if tx.Metadata().Get(
						[]byte("handoffcoins")) != nil {

						resumed++
					}
					return nil
				}))
				require.Zero(t, r.BestSnapshot().Height)
				require.NoError(t, handOver(t, r, next.blocks,
					t.TempDir()))
				if next == main {
					require.Equal(t, mainOnly, r.dump(t))
				} else {
					require.Equal(t, forkOnly,
						coins(r.dump(t)))
				}
				r = r.reopen(t)
				require.EqualValues(t, len(next.blocks),
					r.BestSnapshot().Height)
			}

			// Without that option, neither way to go on may find
			// anything but genesis.
			n = openNode(t, n.path)
			require.Zero(t, n.BestSnapshot().Height)
			for row := range n.dump(t) {
				require.NotContains(t, row, "/utxosetv2/")
			}
			copied := filepath.Join(dir, "copy")
			require.NoError(t, n.db.Close())
			require.NoError(t, os.CopyFS(copied, os.DirFS(n.path)))

			again := openNode(t, n.path)
			require.NoError(t, handOver(t, again, main.blocks, dir))
			require.Equal(t, mainOnly, again.dump(t))
			again.process(t, fork.blocks)
			requireSame(t, want, again)

			alone := openNode(t, copied)
			alone.process(t, main.blocks)
			alone.process(t, fork.blocks)
			requireSame(t, want, alone)
		})
	}
	require.Greater(t, resumed, 10)
}

// partialIndex has no entries for some blocks, as if they had been checked without
// the index.
type partialIndex struct {
	*indexers.CfIndex
	missing func(height int32) bool
}

func (p *partialIndex) HandoffBlock(block *btcutil.Block,
	spent []blockchain.SpentTxOut) (func(database.Tx) error, int, error) {

	if p.missing(block.Height()) {
		return func(database.Tx) error { return nil }, 0, nil
	}

	return p.CfIndex.HandoffBlock(block, spent)
}

// loadIndexed opens the chain with the filter index.
func (n *node) loadIndexed(t *testing.T) {
	params := ownDeployments(chaincfg.RegressionNetParams)
	chain, err := blockchain.New(&blockchain.Config{
		DB: n.db, ChainParams: &params,
		TimeSource: blockchain.NewMedianTime(),
		SigCache:   txscript.NewSigCache(1000),
		IndexManager: indexers.NewManager(n.db, []indexers.Indexer{
			indexers.NewCfIndex(n.db, &params),
		}),
	})
	require.NoError(t, err)
	n.BlockChain = chain
}

// TestHandoffFilters checks that a handoff leaves the same filter index as
// connecting every block does, also after a crash.
func TestHandoffFilters(t *testing.T) {
	t.Parallel()
	const tip, many = 300, 1 << 30
	rng := rand.New(rand.NewPCG(7, 8))
	main := (&branch{rng: rng}).mine(tip)
	fork := main.fork(tip - 3).mine(5)
	dir := t.TempDir()
	want := openNode(t, filepath.Join(dir, "want"))
	want.loadIndexed(t)
	want.process(t, main.blocks)
	atTip := want.dump(t)
	want.process(t, fork.blocks)

	never := func(int32) bool { return false }
	tests := []struct {
		name    string
		crash   int
		missing func(int32) bool
	}{
		{"all", many, never},
		{"last missing", many, func(h int32) bool { return h == tip }},
		{"first missing", many, func(h int32) bool { return h == 1 }},
		{"some missing", many, func(h int32) bool { return h%50 == 0 }},
		{"crash at the first write of the sync", 1, never},
		{"crash", 4, never},
		{"crash at the commit", -1, never},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			n := openNode(t, filepath.Join(dir, "db"))

			// btcd has been started before without any peers.
			n.loadIndexed(t)
			db := &crashingDB{DB: n.db, left: many}
			n.load(t, db)
			n.config.Indexes = []blockchain.HandoffIndex{&partialIndex{
				indexers.NewCfIndex(n.db,
					&chaincfg.RegressionNetParams),
				test.missing,
			}}
			db.left = test.crash
			err := handOver(t, n, main.blocks, dir)
			if test.crash != many {
				require.ErrorIs(t, err, errCrash)
				indexes := n.config.Indexes
				require.NoError(t, n.db.Close())
				n = openNodeWith(t, n.path, true)
				indexes[0].(*partialIndex).CfIndex =
					indexers.NewCfIndex(n.db,
						&chaincfg.RegressionNetParams)
				n.config.Indexes = indexes
				err = handOver(t, n, main.blocks, t.TempDir())
			}
			require.NoError(t, err)
			if test.name == "all" {
				require.Equal(t, atTip, n.dump(t))
			}

			// The index manager adds what is missing.
			n = n.reopen(t)
			n.loadIndexed(t)
			require.Equal(t, atTip, n.dump(t))
			n.process(t, fork.blocks)
			requireSame(t, want, n)
		})
	}
}

// TestHandoffInvalid checks that a script which fails when the coins are already
// being written leaves a chain at the genesis block.
func TestHandoffInvalid(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(5, 6))
	good := (&branch{rng: rng}).mine(150)
	bad := good.fork(150).spendBadly()
	dir := t.TempDir()
	n := openNode(t, filepath.Join(dir, "db"))
	var rule blockchain.RuleError
	require.ErrorAs(t, handOver(t, n, bad.blocks, dir), &rule)
	require.Equal(t, blockchain.ErrScriptMalformed, rule.ErrorCode)

	n = n.reopen(t)
	require.Zero(t, n.BestSnapshot().Height)
	for row := range n.dump(t) {
		require.NotContains(t, row, "/utxosetv2/")
	}
	n.process(t, good.blocks)
	require.EqualValues(t, 150, n.BestSnapshot().Height)
}

// TestHandoffRefuses checks the conditions for a handoff.
func TestHandoffRefuses(t *testing.T) {
	t.Parallel()
	main := (&branch{rng: rand.New(rand.NewPCG(3, 4))}).mine(3)
	dir := t.TempDir()
	n := openNode(t, filepath.Join(dir, "db"))
	_, err := n.NewHandoff(1, blockchain.HandoffConfig{})
	require.ErrorContains(t, err, "no header")
	for _, block := range main.blocks {
		_, err := n.ProcessBlockHeader(
			&block.Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}
	h, err := n.NewHandoff(2, blockchain.HandoffConfig{})
	require.NoError(t, err)
	_, err = n.NewHandoff(2, blockchain.HandoffConfig{})
	require.ErrorContains(t, err, "in progress")
	require.Error(t, h.Commit())

	// A block that isn't on the chain, or has the wrong number of spends.
	stray := btcutil.NewBlock(main.blocks[0])
	stray.SetHeight(2)
	require.Error(t, h.PutSpent(stray, nil))
	stray.SetHeight(1)
	require.Error(t, h.PutSpent(stray, make([]blockchain.SpentTxOut, 1)))
	require.NoError(t, h.PutSpent(stray, nil))

	// Nothing was loaded, so the chain can go on by itself.
	require.NoError(t, h.Abort())
	n.process(t, main.blocks)
	require.EqualValues(t, 3, n.BestSnapshot().Height)
	_, err = n.NewHandoff(3, blockchain.HandoffConfig{})
	require.ErrorContains(t, err, "at height 3 already")
	require.NotEqual(t, chainhash.Hash{}, n.BestSnapshot().Hash)
}

// addHeaders gives a node the headers of blocks.
func (n *node) addHeaders(t *testing.T, blocks []*wire.MsgBlock) {
	for _, block := range blocks {
		_, err := n.ProcessBlockHeader(
			&block.Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}
}

// TestHandoffPrune gives up a handoff, whose blocks are then stored in the order
// in which they came. Whether btcd goes on by itself or after a second handoff
// to a lower height, pruning must leave it the blocks that it may need.
func TestHandoffPrune(t *testing.T) {
	t.Parallel()
	const (
		tip      = 1200
		keep     = 288
		fileSize = 40_000
	)
	main := (&branch{rng: rand.New(rand.NewPCG(9, 9))}).mine(tip)
	order := rand.New(rand.NewPCG(1, 1))
	abandon := func(t *testing.T, n *node, window int) {
		n.addHeaders(t, main.blocks)
		h, err := n.NewHandoff(tip, blockchain.HandoffConfig{})
		require.NoError(t, err)
		for lo := 0; lo < tip; lo += window {
			blocks := main.blocks[lo:min(lo+window, tip)]
			for _, i := range order.Perm(len(blocks)) {
				require.NoError(t, h.StoreBlock(
					btcutil.NewBlock(blocks[i]), i%8 == 0,
				))
			}
		}
		require.NoError(t, h.Abort())
	}

	for _, second := range []int{0, 500} {
		for _, window := range []int{64, 300, tip} {
			name := fmt.Sprintf("second=%d/window=%d", second, window)
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				n := openNode(t, filepath.Join(dir, "db"))
				ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
					abandon(t, n, window)
					if second > 0 {
						require.NoError(t, handOver(t, n,
							main.blocks[:second], dir))
					}
				})
				ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
					testPruned(t, n, main, second, 3*fileSize, keep)
				})

				// In a random order, every file has recent blocks.
				var pruned bool
				err := n.db.View(func(tx database.Tx) error {
					var err error
					pruned, err = tx.BeenPruned()
					return err
				})
				require.NoError(t, err)
				require.True(t, pruned || window == tip)
			})
		}
	}
}

// testPruned connects the blocks of main after a height in a chain that prunes.
func testPruned(t *testing.T, n *node, main *branch, height int, target uint64,
	keep int) {

	require.NoError(t, n.loadPruned(n.db, target))
	hashes := make([]chainhash.Hash, len(main.blocks))
	for i, block := range main.blocks {
		hashes[i] = block.BlockHash()
	}
	for i := height; i < len(main.blocks); i++ {
		_, _, err := n.ProcessBlock(
			btcutil.NewBlock(main.blocks[i]), blockchain.BFNone,
		)
		require.NoError(t, err)
		var missing int
		err = n.db.View(func(tx database.Tx) error {
			has, err := tx.HasBlocks(hashes[max(i+1-keep, 0) : i+1])
			for _, ok := range has {
				if !ok {
					missing++
				}
			}
			return err
		})
		require.NoError(t, err)
		require.Zero(t, missing, "height %d", i+1)
	}

	// The chain opens again and can still leave all the blocks that it kept.
	require.NoError(t, n.FlushUtxoCache(blockchain.FlushRequired))
	require.NoError(t, n.loadPruned(n.db, target))
	side := main.fork(len(main.blocks) - keep + 1).mine(keep)
	n.process(t, side.blocks[len(main.blocks)-keep+1:])
	require.Equal(t, side.blocks[len(side.blocks)-1].BlockHash(),
		n.BestSnapshot().Hash)
}

// TestHandoffOver checks that nothing can be done with a handoff that has ended,
// and that it doesn't end a later one.
func TestHandoffOver(t *testing.T) {
	t.Parallel()
	const tip = 120
	main := (&branch{rng: rand.New(rand.NewPCG(11, 9))}).mine(tip + 10)
	dir := t.TempDir()
	n := openNode(t, filepath.Join(dir, "db"))
	n.addHeaders(t, main.blocks)
	block := btcutil.NewBlock(main.blocks[0])
	block.SetHeight(1)

	// An orphan is not remembered.
	next := btcutil.NewBlock(main.blocks[tip])
	_, orphan, err := n.ProcessBlock(next, blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, orphan)

	first, err := n.NewHandoff(tip, blockchain.HandoffConfig{})
	require.NoError(t, err)
	require.False(t, n.IsKnownOrphan(next.Hash()))
	require.NoError(t, first.Abort())

	archive, err := OpenArchive(filepath.Join(dir, "archive"))
	require.NoError(t, err)
	defer func() { require.NoError(t, archive.Close()) }()
	store, err := NewChainStore(
		n.BlockChain, tip, archive, blockchain.HandoffConfig{},
	)
	require.NoError(t, err)
	require.NoError(t, first.Abort())
	_, err = n.NewHandoff(tip, blockchain.HandoffConfig{})
	require.ErrorContains(t, err, "in progress")

	cfg := DefaultConfig()
	cfg.Chain, cfg.Archive, cfg.Verified = n.BlockChain, store, store.Verified
	cfg.Joined = store.Joined(2, 1<<20)
	cfg.Dir = filepath.Join(dir, "tmp")
	cfg.Tip, cfg.Workers = tip, 2
	p, err := New(cfg)
	require.NoError(t, err)
	for i, block := range main.blocks[:tip] {
		block := btcutil.NewBlock(block)
		block.SetHeight(int32(i + 1))
		require.NoError(t, p.AddBlock(int32(i+1), block))
	}
	result, err := p.Wait()
	require.NoError(t, err)
	defer func() { require.NoError(t, result.UTXOs.Close()) }()
	require.ErrorContains(t, first.LoadCoins(t.Context(), result.UTXOs, 2,
		1<<20), "over")
	require.NoError(t, store.Finish())

	n.process(t, main.blocks)
	want := n.dump(t)
	for _, h := range []*blockchain.Handoff{first, store.handoff} {
		require.ErrorContains(t, h.StoreBlock(block, true), "over")
		require.ErrorContains(t, h.PutSpent(block, nil), "over")
		require.ErrorContains(t, h.LoadCoins(t.Context(), result.UTXOs,
			2, 1<<20), "over")
		require.Error(t, h.Commit())
		require.NoError(t, h.Abort())
	}
	require.EqualValues(t, tip+10, n.BestSnapshot().Height)
	require.Equal(t, want, n.dump(t))
}

// TestHandoffInvalidated checks that a chain can't be moved past a block that
// was marked as invalid.
func TestHandoffInvalidated(t *testing.T) {
	t.Parallel()
	main := (&branch{rng: rand.New(rand.NewPCG(3, 4))}).mine(5)
	n := openNode(t, filepath.Join(t.TempDir(), "db"))
	n.addHeaders(t, main.blocks)
	hash := main.blocks[2].BlockHash()
	require.NoError(t, n.InvalidateBlock(&hash))
	_, err := n.NewHandoff(4, blockchain.HandoffConfig{})
	require.Error(t, err)
	h, err := n.NewHandoff(2, blockchain.HandoffConfig{})
	require.NoError(t, err)
	require.NoError(t, h.Abort())
}

// lossyStore keeps one block out of the database.
type lossyStore struct {
	*ChainStore
	lost   int32
	raw    []byte
	stored atomic.Int32
}

func (s *lossyStore) Put(height int32, raw []byte) error {
	if height == s.lost {
		s.raw = raw
		return nil
	}
	s.stored.Add(1)

	return s.ChainStore.Put(height, raw)
}

func (s *lossyStore) Get(height int32) ([]byte, error) {
	if height == s.lost {
		return s.raw, nil
	}

	return s.ChainStore.Get(height)
}

// TestHandoffMissing checks that the chain doesn't move if a block is not
// stored, although it was checked.
func TestHandoffMissing(t *testing.T) {
	t.Parallel()
	const tip = 20
	main := (&branch{rng: rand.New(rand.NewPCG(3, 4))}).mine(tip)
	dir := t.TempDir()
	n := openNode(t, filepath.Join(dir, "db"))
	n.addHeaders(t, main.blocks)
	archive, err := OpenArchive(filepath.Join(dir, "archive"))
	require.NoError(t, err)
	defer func() { require.NoError(t, archive.Close()) }()
	store, err := NewChainStore(
		n.BlockChain, tip, archive, blockchain.HandoffConfig{},
	)
	require.NoError(t, err)

	lossy := &lossyStore{ChainStore: store, lost: 7}
	cfg := DefaultConfig()
	cfg.Chain, cfg.Archive, cfg.Verified = n.BlockChain, lossy, store.Verified
	cfg.Joined = store.Joined(2, 1<<20)
	cfg.Dir = filepath.Join(dir, "tmp")
	cfg.Tip, cfg.Workers = tip, 2
	p, err := New(cfg)
	require.NoError(t, err)
	for i, block := range main.blocks {
		block := btcutil.NewBlock(block)
		block.SetHeight(int32(i + 1))
		require.NoError(t, p.AddBlock(int32(i+1), block))
	}
	result, err := p.Wait()
	require.NoError(t, err)
	defer func() { require.NoError(t, result.UTXOs.Close()) }()
	require.EqualValues(t, tip-1, lossy.stored.Load())
	require.ErrorContains(t, store.Finish(), "height 7 is not stored")
	require.NoError(t, store.Abort())

	n = n.reopen(t)
	require.Zero(t, n.BestSnapshot().Height)
	n.process(t, main.blocks)
	require.EqualValues(t, tip, n.BestSnapshot().Height)
}

// TestHandoffReorgBack leaves the last blocks of a handoff and returns to them
// after pruning. An archive has all blocks but these, so they are stored first.
func TestHandoffReorgBack(t *testing.T) {
	t.Parallel()
	const (
		tip      = 900
		depth    = 3
		fileSize = 40_000
	)
	main := (&branch{rng: rand.New(rand.NewPCG(9, 9))}).mine(tip)
	dir := t.TempDir()
	n := openNode(t, filepath.Join(dir, "db"))
	archive, err := OpenArchive(filepath.Join(dir, "archive"))
	require.NoError(t, err)
	for i, block := range main.blocks[:tip-depth] {
		raw, err := btcutil.NewBlock(block).Bytes()
		require.NoError(t, err)
		require.NoError(t, archive.Put(int32(i+1), raw))
	}
	require.NoError(t, archive.Close())

	ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
		require.NoError(t, handOver(t, n, main.blocks, dir))
	})
	n = n.reopen(t)
	ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
		require.NoError(t, n.loadPruned(n.db, 2*fileSize))
		side := main.fork(tip - depth).mine(depth + 1)
		back := main.fork(tip).mine(4)
		for _, b := range []*branch{side, back} {
			n.process(t, b.blocks[tip-depth:])
			require.Equal(t, b.blocks[len(b.blocks)-1].BlockHash(),
				n.BestSnapshot().Hash)
		}
	})
}

// TestHandoffPruneCrash kills a pruning node that goes on after an abandoned
// handoff, which stored the last blocks first.
func TestHandoffPruneCrash(t *testing.T) {
	t.Parallel()
	const (
		tip      = 900
		fileSize = 40_000
	)
	main := (&branch{rng: rand.New(rand.NewPCG(9, 9))}).mine(tip)
	dir := t.TempDir()
	n := openNode(t, filepath.Join(dir, "db"))
	n.addHeaders(t, main.blocks)
	ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
		h, err := n.NewHandoff(tip, blockchain.HandoffConfig{})
		require.NoError(t, err)
		for i := range main.blocks {
			block := main.blocks[(i+tip-20)%tip]
			require.NoError(t, h.StoreBlock(
				btcutil.NewBlock(block), true,
			))
		}
		require.NoError(t, h.Abort())
	})
	n = n.reopen(t)
	copied := filepath.Join(dir, "copy")
	ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
		require.NoError(t, n.loadPruned(n.db, 2*fileSize))
		n.process(t, main.blocks[:440])
		copyDatabase(t, copied, n.path)
	})

	crashed := openNode(t, copied)
	ffldb.TstRunWithMaxBlockFileSize(crashed.db, fileSize, func() {
		height := int(crashed.BestSnapshot().Height)
		testPruned(t, crashed, main, height, 2*fileSize, 288)
	})
}

// TestHandoffPrunes prunes during the sync and fails at some of the times that
// this happens. A later sync goes on from there, or btcd does by itself.
func TestHandoffPrunes(t *testing.T) {
	t.Parallel()
	const (
		tip      = 1500
		keep     = 288
		fileSize = 40_000
		target   = 3 * fileSize
	)
	main := (&branch{rng: rand.New(rand.NewPCG(9, 10))}).mine(tip)
	params := &chaincfg.RegressionNetParams
	dir := t.TempDir()
	want := openNode(t, filepath.Join(dir, "want"))
	want.loadIndexed(t)
	want.process(t, main.blocks)

	// The spend journal only has the blocks that are there.
	rows := func(n *node) map[string]string {
		found := n.dump(t)
		maps.DeleteFunc(found, func(k, _ string) bool {
			return strings.HasPrefix(k, "/spendjournal/")
		})
		return found
	}
	stored := func(n *node) (count int) {
		require.NoError(t, n.db.View(func(tx database.Tx) error {
			for h, block := range main.blocks {
				hash := block.BlockHash()
				has, err := tx.HasBlock(&hash)
				require.NoError(t, err)
				if has {
					count++
				}
				require.True(t, has || h+1 <= tip-keep, h+1)
				spent := tx.Metadata().Bucket(
					[]byte("spendjournal")).Get(hash[:])
				if !has {
					require.Nil(t, spent)
				}
			}
			return nil
		}))
		return count
	}
	configure := func(n *node) {
		n.config = blockchain.HandoffConfig{
			Indexes: []blockchain.HandoffIndex{
				indexers.NewCfIndex(n.db, params),
			},
			PruneTarget: target,
		}
	}

	for _, alone := range []bool{false, true} {
		t.Run(fmt.Sprintf("alone=%v", alone), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "db")
			open := func() *node {
				n := openNodeWith(t, path, true)
				own := ownDeployments(*params)
				chain, err := blockchain.New(&blockchain.Config{
					DB: n.db, ChainParams: &own,
					ResumeHandoff: true,
					TimeSource:    blockchain.NewMedianTime(),
					SigCache:      txscript.NewSigCache(1000),
				})
				require.NoError(t, err)
				n.BlockChain = chain
				configure(n)

				return n
			}
			n := open()
			var pruned int
			for range 6 {
				before, left := rand.IntN(2) == 0, 1+rand.IntN(8)
				n.release = func(store *ChainStore,
					done func(int32) bool) error {

					// Blocks shouldn't come faster than
					// checkpoints.
					if left--; left > 0 {
						return store.Release(done)
					}
					if !before {
						err := store.Release(done)
						if err != nil {
							return err
						}
					}
					return errCrash
				}
				var err error
				ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize,
					func() {
						err = handOver(t, n, main.blocks, dir)
					})
				if err == nil {
					break
				}
				require.ErrorIs(t, err, errCrash)
				require.NoError(t, n.db.View(func(
					tx database.Tx) error {

					been, err := tx.BeenPruned()
					if been {
						pruned++
					}
					return err
				}))
				require.NoError(t, n.db.Close())
				n = open()
			}
			t.Logf("%d runs ended with fewer blocks", pruned)

			// The last run may have just begun to load the coins,
			// and there is nothing to go on from.
			if n.BestSnapshot().Height == 0 {
				require.Positive(t, pruned)
				require.NoError(t, n.db.Update(func(
					tx database.Tx) error {

					meta := tx.Metadata()
					return errors.Join(
						meta.Delete([]byte("handoffcoins")),
						meta.Put([]byte("utxostateconsistency"),
							[]byte("clearing")),
					)
				}))
				require.NoError(t, n.db.Close())
				n = open()
			}
			if n.BestSnapshot().Height == 0 && alone {
				ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize,
					func() { testPruned(t, n, main, 0, target, keep) })
				return
			}
			if n.BestSnapshot().Height == 0 {
				n.release = nil
				ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize,
					func() {
						require.NoError(t, handOver(
							t, n, main.blocks, dir,
						))
					})
			}
			require.EqualValues(t, tip, n.BestSnapshot().Height)
			require.Equal(t, rows(want), rows(n))
			t.Logf("%d of %d blocks left", stored(n), tip)

			// The chain opens again, and can leave its last blocks.
			n = n.reopen(t)
			ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
				require.NoError(t, n.loadPruned(n.db, target))
				side := main.fork(tip - keep + 1).mine(keep)
				n.process(t, side.blocks[tip-keep+1:])
				require.Equal(t,
					side.blocks[len(side.blocks)-1].BlockHash(),
					n.BestSnapshot().Hash)
			})
		})
	}
}
