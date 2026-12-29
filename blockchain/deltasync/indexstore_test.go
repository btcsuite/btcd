// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// withIndexes opens the chain with an index manager.
func (n *node) withIndexes(t *testing.T, manager blockchain.IndexManager) {
	params := ownDeployments(chaincfg.RegressionNetParams)
	chain, err := blockchain.New(&blockchain.Config{
		DB: n.db, ChainParams: &params,
		TimeSource:   blockchain.NewMedianTime(),
		SigCache:     txscript.NewSigCache(1000),
		IndexManager: manager,
	})
	require.NoError(t, err)
	n.BlockChain = chain
}

// storeOf returns the index store of a node, which isn't open yet.
func storeOf(t *testing.T, n *node) *indexers.StoreIndex {
	store := indexers.NewStoreIndex(filepath.Join(filepath.Dir(n.path), "idx"),
		n.db, &chaincfg.RegressionNetParams, true, nil)
	t.Cleanup(func() { _ = store.Close() })

	return store
}

// indexed is a node with a transaction and an address index.
type indexed struct {
	*node
	txs   *indexers.TxIndex
	addrs *indexers.AddrIndex
}

// openStored opens a node with the index store.
func openStored(t *testing.T, path string) (*indexed, *indexers.StoreIndex) {
	n := openNodeWith(t, path, false)
	store := storeOf(t, n)
	n.withIndexes(t, store)

	return &indexed{n, indexers.NewStoreTxIndex(store),
		indexers.NewStoreAddrIndex(store)}, store
}

// requireSameIndexes checks that two nodes find the same transactions, among those of
// all the branches.
func requireSameIndexes(t *testing.T, want, got *indexed, branches ...*branch) {
	t.Helper()
	require.Equal(t, want.BestSnapshot().Hash, got.BestSnapshot().Hash)
	found := 0
	check := func(id *chainhash.Hash) {
		a, err := want.txs.TxBlockRegion(id)
		require.NoError(t, err)
		b, err := got.txs.TxBlockRegion(id)
		require.NoError(t, err)
		require.Equal(t, a, b)
		if a != nil {
			found++
		}
	}
	for _, b := range branches {
		for _, block := range b.blocks {
			for _, tx := range block.Transactions {
				id := tx.TxHash()
				check(&id)
			}
		}
	}
	require.NotZero(t, found)
	for i := range testAddrs {
		addr, _ := testAddr(i)
		for _, reverse := range []bool{false, true} {
			a, _, err := want.addrs.TxRegionsForAddress(
				nil, addr, 3, 1000, reverse)
			require.NoError(t, err)
			b, _, err := got.addrs.TxRegionsForAddress(
				nil, addr, 3, 1000, reverse)
			require.NoError(t, err)
			require.Greater(t, len(a), 5)
			require.Equal(t, a, b)
		}
	}
}

// TestHandoffIndexStore checks that a handoff leaves an index store that finds the
// same as the indexes in the database, also after a crash, and that the store follows
// the chain when either of them was used without the other.
func TestHandoffIndexStore(t *testing.T) {
	t.Parallel()
	const tip, many = 300, 1 << 30
	rng := rand.New(rand.NewPCG(11, 12))
	main := (&branch{rng: rng, addrs: true}).mine(tip)
	fork := main.fork(tip - 30).mine(35)

	reference := func(b *branch) *indexed {
		n := openNode(t, filepath.Join(t.TempDir(), "want"))
		params := &chaincfg.RegressionNetParams
		w := &indexed{n, indexers.NewTxIndex(n.db),
			indexers.NewAddrIndex(n.db, params)}
		n.withIndexes(t, indexers.NewManager(n.db,
			[]indexers.Indexer{w.txs, w.addrs}))
		n.process(t, b.blocks)

		return w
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
			store := storeOf(t, n)
			db := &crashingDB{DB: n.db, left: many}
			n.load(t, db)
			n.config.Indexes = []blockchain.HandoffIndex{store}
			db.left = test.crash
			err := handOver(t, n, test.first.blocks, dir)
			if test.crash != many {
				require.ErrorIs(t, err, errCrash)
				require.NoError(t, store.Close())
				require.NoError(t, n.db.Close())

				// The normal sync can take over instead.
				copied := t.TempDir()
				require.NoError(t, os.CopyFS(copied, os.DirFS(dir)))
				other, _ := openStored(t, filepath.Join(copied, "db"))
				other.process(t, main.blocks)
				requireSameIndexes(t, wantMain, other, main, fork)

				n = openNodeWith(t, n.path, true)
				store = storeOf(t, n)
				n.config.Indexes = []blockchain.HandoffIndex{store}
				err = handOver(t, n, main.blocks, t.TempDir())
			}
			require.NoError(t, err)
			require.NoError(t, store.Close())
			require.NoError(t, n.db.Close())

			got, store := openStored(t, n.path)
			requireSameIndexes(t, wantMain, got, main, fork)
			got.process(t, fork.blocks)
			requireSameIndexes(t, wantFork, got, main, fork)
			require.NoError(t, store.Close())

			// The chain goes back without the store.
			hash := fork.blocks[len(fork.blocks)-10].BlockHash()
			got.load(t, got.db)
			require.NoError(t, got.InvalidateBlock(&hash))
			require.NoError(t, got.db.Close())
			got, store = openStored(t, n.path)
			requireSameIndexes(t, wantMain, got, main, fork)

			// It goes on without the store.
			require.NoError(t, store.Close())
			got.load(t, got.db)
			require.NoError(t, got.ReconsiderBlock(&hash))
			require.NoError(t, got.db.Close())
			got, store = openStored(t, n.path)
			requireSameIndexes(t, wantFork, got, main, fork)
			require.NoError(t, store.Close())
			if test.first != main {
				// It was built again, and this chain is so
				// short that all of it is only in memory.
				return
			}
			sum, err := indexers.CheckStore(got.db,
				&chaincfg.RegressionNetParams,
				filepath.Join(dir, "idx"), 100, 3, 2, 1)
			require.NoError(t, err)
			require.NotZero(t, sum.Addrs)
		})
	}

	// A chain that is there already is indexed when the store is opened.
	n := openNode(t, filepath.Join(t.TempDir(), "db"))
	n.process(t, main.blocks)
	require.NoError(t, n.db.Close())
	got, _ := openStored(t, n.path)
	requireSameIndexes(t, wantMain, got, main, fork)
}

// TestIndexStoreMixed starts a node whose store has a block of another chain below
// blocks of the right one. That is what is left if a sync to that chain was cut short,
// and so was one to this chain, before the normal sync did the rest.
func TestIndexStoreMixed(t *testing.T) {
	t.Parallel()
	const tip, wrong = 90, 50
	rng := rand.New(rand.NewPCG(13, 14))
	main := (&branch{rng: rng}).mine(tip)
	other := main.fork(wrong - 1).mine(1)

	n := openNode(t, filepath.Join(t.TempDir(), "db"))
	n.process(t, main.blocks)
	store := storeOf(t, n)
	require.NoError(t, store.PrepareHandoff(nil))
	for i, msg := range main.blocks {
		if i+1 == wrong {
			msg = other.blocks[i]
		}

		// These blocks are too low to spend anything.
		block := btcutil.NewBlock(msg)
		block.SetHeight(int32(i + 1))
		_, _, err := store.HandoffBlock(block, nil)
		require.NoError(t, err)
	}
	require.NoError(t, store.SyncHandoff())
	require.NoError(t, store.Close())
	require.NoError(t, n.db.Close())

	got, _ := openStored(t, n.path)
	for i, msg := range main.blocks {
		id := msg.Transactions[0].TxHash()
		region, err := got.txs.TxBlockRegion(&id)
		require.NoError(t, err)
		require.NotNil(t, region, "block %d", i+1)
		require.Equal(t, msg.BlockHash(), *region.Hash)
	}
	id := other.blocks[wrong-1].Transactions[0].TxHash()
	region, err := got.txs.TxBlockRegion(&id)
	require.NoError(t, err)
	require.Nil(t, region)
}
