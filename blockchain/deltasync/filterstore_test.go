// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/filterstore"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// filtersOf returns the filter store of a node, which isn't open yet.
func filtersOf(t *testing.T, n *node) *indexers.FilterIndex {
	index := indexers.NewFilterIndex(
		filepath.Join(filepath.Dir(n.path), "filters"), n.db,
		&chaincfg.RegressionNetParams, nil,
	)
	t.Cleanup(func() { _ = index.Close() })

	return index
}

// filtered is a node with compact filters.
type filtered struct {
	*node
	filters *indexers.CfIndex
}

// openFiltered opens a node with the filter store.
func openFiltered(t *testing.T, path string) (*filtered, *indexers.FilterIndex) {
	n := openNodeWith(t, path, false)
	index := filtersOf(t, n)
	n.withIndexes(t, index)

	return &filtered{n, indexers.NewStoreCfIndex(index)}, index
}

// requireSameFilters checks that two nodes have the same tip, and find the same for all
// blocks of the branches.
func requireSameFilters(t *testing.T, want, got *filtered, branches ...*branch) {
	t.Helper()
	require.Equal(t, want.BestSnapshot().Hash, got.BestSnapshot().Hash)
	hashes := []*chainhash.Hash{chaincfg.RegressionNetParams.GenesisHash}
	for _, b := range branches {
		for _, block := range b.blocks {
			hash := block.BlockHash()
			hashes = append(hashes, &hash)
		}
	}
	const kind = wire.GCSFilterRegular
	found := 0
	for i, find := range []func(*indexers.CfIndex) ([][]byte, error){
		func(c *indexers.CfIndex) ([][]byte, error) {
			return c.FiltersByBlockHashes(hashes, kind)
		},
		func(c *indexers.CfIndex) ([][]byte, error) {
			return c.FilterHeadersByBlockHashes(hashes, kind)
		},
		func(c *indexers.CfIndex) ([][]byte, error) {
			return c.FilterHashesByBlockHashes(hashes, kind)
		},
	} {
		a, err := find(want.filters)
		require.NoError(t, err)
		b, err := find(got.filters)
		require.NoError(t, err)
		require.Len(t, b, len(a))
		for j := range a {
			require.Equal(t, string(a[j]), string(b[j]),
				"part %d of %v", i, hashes[j])
			if len(a[j]) > 0 {
				found++
			}
		}
	}
	require.Greater(t, found, 3*int(want.BestSnapshot().Height))
}

// databaseFilters returns the rows of the filter index in the database.
func databaseFilters(t *testing.T, n *node) map[string]string {
	rows := n.dump(t)
	for row := range rows {
		if !strings.Contains(row, "/cfindexparentbucket/") {
			delete(rows, row)
		}
	}

	return rows
}

// TestHandoffFilterStore checks that a handoff leaves a filter store with the same
// filters as the index in the database, also after a crash, and that the store follows
// the chain when either of them was used without the other.
func TestHandoffFilterStore(t *testing.T) {
	t.Parallel()
	const tip, many = 300, 1 << 30
	rng := rand.New(rand.NewPCG(15, 16))
	main := (&branch{rng: rng}).mine(tip)
	fork := main.fork(tip - 30).mine(35)

	reference := func(b *branch) *filtered {
		n := openNode(t, filepath.Join(t.TempDir(), "want"))
		n.loadIndexed(t)
		n.process(t, b.blocks)

		return &filtered{n, indexers.NewCfIndex(
			n.db, &chaincfg.RegressionNetParams,
		)}
	}
	wantMain, wantFork := reference(main), reference(fork)

	tests := []struct {
		name  string
		crash int
		// first is the chain of the handoff that crashes.
		first *branch
	}{
		{"all", many, main},
		{"crash at the first write of the sync", 1, main},
		{"crash early", 4, main},
		{"crash later", 12, main},
		{"crash at the commit", -1, main},
		{"crash on another chain", -1, fork},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			n := openNode(t, filepath.Join(dir, "db"))
			index := filtersOf(t, n)
			db := &crashingDB{DB: n.db, left: many}
			n.load(t, db)
			n.config.Indexes = []blockchain.HandoffIndex{index}
			db.left = test.crash
			err := handOver(t, n, test.first.blocks, dir)
			if test.crash != many {
				require.ErrorIs(t, err, errCrash)
				require.NoError(t, index.Close())
				require.NoError(t, n.db.Close())

				// The normal sync can take over instead.
				copied := t.TempDir()
				require.NoError(t, os.CopyFS(copied, os.DirFS(dir)))
				other, _ := openFiltered(t, filepath.Join(copied, "db"))
				other.process(t, main.blocks)
				requireSameFilters(t, wantMain, other, main, fork)

				n = openNodeWith(t, n.path, true)
				index = filtersOf(t, n)
				n.config.Indexes = []blockchain.HandoffIndex{index}
				err = handOver(t, n, main.blocks, t.TempDir())
			}
			require.NoError(t, err)
			require.NoError(t, index.Close())
			require.NoError(t, n.db.Close())

			got, index := openFiltered(t, n.path)
			requireSameFilters(t, wantMain, got, main, fork)
			got.process(t, fork.blocks)
			requireSameFilters(t, wantFork, got, main, fork)
			require.Empty(t, databaseFilters(t, got.node))
			require.NoError(t, index.Close())

			// The chain goes back without the store.
			hash := fork.blocks[len(fork.blocks)-10].BlockHash()
			got.load(t, got.db)
			require.NoError(t, got.InvalidateBlock(&hash))
			require.NoError(t, got.db.Close())
			got, index = openFiltered(t, n.path)
			requireSameFilters(t, wantMain, got, main, fork)

			// It goes on without the store.
			require.NoError(t, index.Close())
			got.load(t, got.db)
			require.NoError(t, got.ReconsiderBlock(&hash))
			require.NoError(t, got.db.Close())
			got, _ = openFiltered(t, n.path)
			requireSameFilters(t, wantFork, got, main, fork)
		})
	}
}

// TestFilterStoreMoves turns the store on for a node that is synced already, with and
// without a filter index in the database. That index is only read, and is used again
// without the store.
func TestFilterStoreMoves(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(17, 18))
	main := (&branch{rng: rng}).mine(200)
	fork := main.fork(190).mine(15)
	cfIndex := func(n *node) *filtered {
		return &filtered{n, indexers.NewCfIndex(
			n.db, &chaincfg.RegressionNetParams,
		)}
	}
	want := openNode(t, filepath.Join(t.TempDir(), "want"))
	want.loadIndexed(t)
	want.process(t, main.blocks)

	// Without an index in the database, the filters are built.
	bare := openNode(t, filepath.Join(t.TempDir(), "db"))
	bare.process(t, main.blocks)
	require.NoError(t, bare.db.Close())
	got, index := openFiltered(t, bare.path)
	requireSameFilters(t, cfIndex(want), got, main)
	require.Empty(t, databaseFilters(t, got.node))
	require.NoError(t, index.Close())
	require.NoError(t, got.db.Close())

	// With one, they are the same, and the index stays as it is.
	old := openNode(t, filepath.Join(t.TempDir(), "db"))
	old.loadIndexed(t)
	old.process(t, main.blocks)
	rows := databaseFilters(t, old)
	require.Len(t, rows, 3*201)
	require.NoError(t, old.db.Close())
	got, index = openFiltered(t, old.path)
	requireSameFilters(t, cfIndex(want), got, main)
	got.process(t, fork.blocks)
	want.process(t, fork.blocks)
	requireSameFilters(t, cfIndex(want), got, main, fork)
	require.Equal(t, rows, databaseFilters(t, got.node))
	require.NoError(t, index.Close())
	require.NoError(t, got.db.Close())

	// It may also be half gone, if a drop was interrupted.
	halfPath := filepath.Join(t.TempDir(), "db")
	require.NoError(t, os.CopyFS(halfPath, os.DirFS(old.path)))
	half := openNodeWith(t, halfPath, false)
	require.NoError(t, half.db.Update(func(dbTx database.Tx) error {
		parent := dbTx.Metadata().Bucket([]byte("cfindexparentbucket"))
		return parent.DeleteBucket([]byte("cf0hashbyhashidx"))
	}))
	require.NoError(t, half.db.Close())
	got, index = openFiltered(t, halfPath)
	requireSameFilters(t, cfIndex(want), got, main, fork)
	require.NoError(t, index.Close())
	require.NoError(t, got.db.Close())

	// Without the store, the index follows the chain again.
	back := openNodeWith(t, old.path, false)
	back.loadIndexed(t)
	requireSameFilters(t, cfIndex(want), cfIndex(back), main, fork)
	require.Equal(t, databaseFilters(t, want), databaseFilters(t, back))
}

// TestCheckFilterStore checks that the tool finds a wrong filter in a store that is
// otherwise in order.
func TestCheckFilterStore(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(19, 20))
	main := (&branch{rng: rng}).mine(120)
	n, index := openFiltered(t, filepath.Join(t.TempDir(), "db"))
	n.process(t, main.blocks)
	require.NoError(t, index.Close())
	dir := filepath.Join(filepath.Dir(n.path), "filters")
	sum, err := indexers.CheckFilterStore(n.db, dir, 1000, 3, 1)
	require.NoError(t, err)
	require.Equal(t, 121, sum.Built)
	require.Len(t, sum.Headers, 121)
	require.NotZero(t, sum.Bytes)

	// The filter of block 100 is that of the block before.
	store, err := filterstore.Open(dir)
	require.NoError(t, err)
	hashes := []chainhash.Hash{*chaincfg.RegressionNetParams.GenesisHash}
	for _, block := range main.blocks {
		hashes = append(hashes, block.BlockHash())
	}
	_, err = store.Settle(func(height int32) (chainhash.Hash, bool) {
		if int(height) >= len(hashes) {
			return chainhash.Hash{}, false
		}

		return hashes[height], true
	})
	require.NoError(t, err)
	filters := make([][]byte, len(hashes))
	for i := range hashes {
		filters[i], err = store.Filter(int32(i), &hashes[i])
		require.NoError(t, err)
	}
	require.NoError(t, store.Truncate(100))
	filters[100] = filters[99]
	for i := 100; i < len(hashes); i++ {
		require.NoError(t, store.Connect(&hashes[i], filters[i]))
	}
	require.NoError(t, store.Close())
	_, err = indexers.CheckFilterStore(n.db, dir, 1000, 3, 1)
	require.ErrorContains(t, err, "at height 100 is wrong")
	_, err = indexers.CheckFilterStore(n.db, dir, 0, 3, 1)
	require.NoError(t, err)
}
