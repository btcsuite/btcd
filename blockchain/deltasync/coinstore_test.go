// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// flushDB is a wrapped database that can be flushed, but not loaded in bulk.
type flushDB struct {
	database.DB
	database.Flusher
}

// openCoins opens a node below a directory that keeps its coins in a store. The
// database is wrapped if there is a crashingDB.
func openCoins(t *testing.T, dir string, resume bool, crash *crashingDB) *node {
	return openCoinsPruned(t, dir, resume, crash, 0)
}

func openCoinsPruned(t *testing.T, dir string, resume bool, crash *crashingDB,
	target uint64) *node {

	params := ownDeployments(chaincfg.RegressionNetParams)
	path := filepath.Join(dir, "db")
	db, err := database.Open("ffldb", path, params.Net)
	if err != nil {
		db, err = database.Create("ffldb", path, params.Net)
	}
	require.NoError(t, err)
	n := &node{db: db, path: path, resume: resume}
	wrapped := flushDB{db, db.(database.Flusher)}
	if crash != nil {
		crash.DB = db
		wrapped.DB = crash
	}
	n.BlockChain, err = blockchain.New(&blockchain.Config{
		DB: wrapped, ChainParams: &params, ResumeHandoff: resume,
		Prune:      target,
		CoinDir:    filepath.Join(dir, "coins"),
		TimeSource: blockchain.NewMedianTime(),
		SigCache:   txscript.NewSigCache(1000),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = n.Close()
		_ = db.Close()
	})

	return n
}

// segment returns the first file with coins below a directory that openCoins uses.
func segment(dir string) string {
	files, _ := filepath.Glob(filepath.Join(dir, "coins", "*"))
	for _, file := range files {
		if filepath.Base(file) != "MANIFEST" {
			return file
		}
	}

	return ""
}

// requireCoins closes a node that openCoins has opened, and compares its store with
// the UTXO set of another node.
func requireCoins(t *testing.T, want, got *node) {
	t.Helper()
	require.NoError(t, want.FlushUtxoCache(blockchain.FlushRequired))
	require.NoError(t, got.FlushUtxoCache(blockchain.FlushRequired))
	require.Equal(t, want.BestSnapshot(), got.BestSnapshot())
	require.NoError(t, got.Close())
	require.NoError(t, got.db.Close())
	store, err := coinstore.Open(
		filepath.Join(filepath.Dir(got.path), "coins"),
		coinstore.DefaultOptions(),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	n, err := blockchain.VerifyCoins(want.db, store)
	require.NoError(t, err)
	require.Greater(t, n, 100)
}

// TestHandoffCoinStore hands over to a chain that has a coin store, and kills it at
// some moments. Whatever is left must be able to go on in every way that there is.
func TestHandoffCoinStore(t *testing.T) {
	t.Parallel()
	const tip = 300
	main := (&branch{rng: rand.New(rand.NewPCG(3, 4))}).mine(tip)
	fork := main.fork(tip - 30).mine(40)
	dir := t.TempDir()
	want := openNode(t, filepath.Join(dir, "want"))
	want.process(t, main.blocks)
	forked := openNode(t, filepath.Join(dir, "forked"))
	forked.process(t, fork.blocks)

	const many = 1 << 30
	counter := &crashingDB{left: many}
	n := openCoins(t, filepath.Join(dir, "count"), false, counter)
	start := counter.left
	require.NoError(t, handOver(t, n, main.blocks, t.TempDir()))
	total := start - counter.left

	// Go to a branch that starts below the handoff, whose blocks were never
	// in the memory of the store.
	n.process(t, fork.blocks)
	requireCoins(t, forked, n)

	loaded := 0
	points := []int{-1, 0, 1, total / 2, many}
	for i := total - 5; i < total; i++ {
		points = append(points, i)
	}
	for _, point := range points {
		t.Run(fmt.Sprint(point), func(t *testing.T) {
			crash := &crashingDB{left: many}
			dir, tmp := t.TempDir(), t.TempDir()
			n := openCoins(t, dir, false, crash)
			crash.left = point
			err := handOver(t, n, main.blocks, tmp)
			if point < 0 || err != nil {
				require.ErrorIs(t, err, errCrash)
			}
			if point < 0 {
				// The coins are no longer those of the genesis
				// block.
				hash := main.blocks[0].BlockHash()
				require.ErrorContains(t, n.InvalidateBlock(&hash),
					"in progress")
			}

			// The database has not written anything of this yet, so
			// a copy is what is left if the process is killed.
			kill := func(name string) string {
				to := filepath.Join(tmp, name)
				require.NoError(t, os.CopyFS(to, os.DirFS(dir)))
				return to
			}

			for i, blocks := range [][]*wire.MsgBlock{
				main.blocks, fork.blocks,
			} {
				path := kill(fmt.Sprint("resume", i))
				var info os.FileInfo
				store, err := coinstore.Open(
					filepath.Join(path, "coins"),
					coinstore.DefaultOptions(),
				)
				if err == nil {
					height, _ := store.Tip()
					if height == tip {
						loaded++
						info, err = os.Stat(segment(path))
						require.NoError(t, err)
					}
					require.NoError(t, store.Close())
				}
				r := openCoins(t, path, true, nil)
				if r.BestSnapshot().Height == 0 {
					require.NoError(t, handOver(t, r, blocks,
						t.TempDir()))
				}

				// A store that is complete is only used for the
				// same block.
				if info != nil {
					now, err := os.Stat(segment(path))
					require.NoError(t, err)
					require.Equal(t, i == 0,
						now.ModTime().Equal(info.ModTime()))
				}
				r.process(t, blocks)
				requireCoins(t, []*node{want, forked}[i], r)
			}

			// The other ways are to connect all blocks, with the store
			// or without it.
			r := openCoins(t, kill("alone"), false, nil)
			r.process(t, main.blocks)
			requireCoins(t, want, r)
			r = openNode(t, filepath.Join(kill("off"), "db"))
			r.process(t, main.blocks)
			requireSame(t, want, r)
		})
	}
	require.Positive(t, loaded)
}

// TestHandoffCoinStorePrunes prunes during a sync into a coin store. The node must
// open again, prune further, and leave its last blocks.
func TestHandoffCoinStorePrunes(t *testing.T) {
	t.Parallel()
	const (
		tip      = 1500
		keep     = 288
		fileSize = 40_000
		target   = 3 * fileSize
	)
	main := (&branch{rng: rand.New(rand.NewPCG(9, 12))}).mine(tip)
	longer := main.fork(tip).mine(300)
	side := longer.fork(tip + 300 - keep + 1).mine(keep)
	dir := t.TempDir()
	want := openNode(t, filepath.Join(dir, "want"))
	want.process(t, main.blocks)

	root := t.TempDir()
	n := openCoins(t, root, true, nil)
	n.config = blockchain.HandoffConfig{PruneTarget: target}
	ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
		require.NoError(t, handOver(t, n, main.blocks, t.TempDir()))
	})
	require.NoError(t, n.db.View(func(tx database.Tx) error {
		been, err := tx.BeenPruned()
		require.True(t, been)
		return err
	}))
	requireCoins(t, want, n)

	for _, b := range []*branch{longer, side} {
		want.process(t, b.blocks)
		n = openCoinsPruned(t, root, false, nil, target)
		ffldb.TstRunWithMaxBlockFileSize(n.db, fileSize, func() {
			known := int(n.BestSnapshot().Height) - keep + 1
			n.process(t, b.blocks[known:])
		})
		requireCoins(t, want, n)
	}
}
