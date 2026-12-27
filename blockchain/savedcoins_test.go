// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// dirState returns the size, time and content of all files in a directory.
func dirState(t *testing.T, dir string) map[string]any {
	type state struct {
		info string
		sum  [32]byte
	}
	files := make(map[string]any)
	require.NoError(t, filepath.Walk(dir, func(path string, info os.FileInfo,
		err error) error {

		if err != nil {
			return err
		}
		s := state{info: info.ModTime().String() + info.Mode().String()}
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			s.sum = sha256.Sum256(raw)
		}
		files[path] = s

		return nil
	}))

	return files
}

// TestSavedCoins reads the coins of nodes that were killed after more blocks than
// their coins on disk have, and checks that no file is touched.
func TestSavedCoins(t *testing.T) {
	c := newCoinTest(t, 3)
	require.NoError(t, c.node.open(true))
	c.ops = append(c.ops, wire.OutPoint{})
	c.tip = c.extend(c.tip, 40)

	// collect returns a function that gathers coins, and the coins.
	collect := func() (func(*wire.OutPoint, *UtxoEntry) error,
		map[wire.OutPoint]btcutil.Amount) {

		var mu sync.Mutex
		coins := make(map[wire.OutPoint]btcutil.Amount)

		return func(op *wire.OutPoint, e *UtxoEntry) error {
			mu.Lock()
			defer mu.Unlock()
			_, ok := coins[*op]
			require.False(t, ok, "coin %v came twice", op)
			coins[*op] = btcutil.Amount(e.Amount())
			require.NotEmpty(t, e.PkScript())

			return nil
		}, coins
	}

	// The coins stay behind, but the blocks and the best state are on disk.
	require.NoError(t, c.plain.FlushUtxoCache(FlushRequired))
	require.NoError(t, c.node.FlushUtxoCache(FlushRequired))
	saved := c.tip
	c.tip = c.extend(c.tip, 7)
	for _, n := range []*coinNode{c.plain, c.node} {
		require.NoError(t, n.db.(database.Flusher).Flush())
	}

	root := t.TempDir()
	copyDir(t, filepath.Join(root, "blocks"), c.plain.path("blocks"))
	before := dirState(t, root)
	meta, err := ffldb.OpenMetadata(filepath.Join(root, "blocks"))
	require.NoError(t, err)
	height, hash, err := SavedBestBlock(meta)
	require.NoError(t, err)
	require.Equal(t, c.tip.Height(), height)
	require.Equal(t, *c.tip.Hash(), hash)
	height, hash, err = SavedCoinsTip(meta)
	require.NoError(t, err)
	require.Equal(t, saved.Height(), height)
	require.Equal(t, *saved.Hash(), hash)
	f, coins := collect()
	require.NoError(t, ForEachSavedCoin(meta, 4, f))
	require.Equal(t, c.free[*saved.Hash()], coins)
	_, ok, err := SavedBlockHeight(meta, &chainhash.Hash{1})
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, meta.Close())
	require.Equal(t, before, dirState(t, root))

	// The node goes on from there as if nobody had looked.
	other := newCoinNode(t)
	other.root = root
	require.NoError(t, other.open(false))
	require.Equal(t, *c.tip.Hash(), other.BestSnapshot().Hash)
	_, err = ffldb.OpenMetadata(other.path("blocks"))
	require.ErrorContains(t, err, "must not be in use")

	// A set that is partly cleared belongs to no block.
	require.NoError(t, other.db.Update(func(dbTx database.Tx) error {
		return dbTx.Metadata().Put(
			utxoStateConsistencyKeyName, []byte(utxoClearing),
		)
	}))
	require.NoError(t, other.db.Close())
	meta, err = ffldb.OpenMetadata(other.path("blocks"))
	require.NoError(t, err)
	_, _, err = SavedCoinsTip(meta)
	require.ErrorIs(t, err, ErrCoinsUnfinished)
	require.NoError(t, meta.Close())

	// The store has files of a merge that a crash has interrupted. Open would
	// delete them.
	root = t.TempDir()
	copyDir(t, root, c.node.path("coins"))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "000000009999.coins"), []byte{1}, 0o600,
	))
	before = dirState(t, root)
	snap, err := coinstore.OpenSnapshot(root, 4)
	require.NoError(t, err)
	height, hash = snap.Tip()
	at := c.byHash[hash]
	require.NotNil(t, at)
	require.Equal(t, at.Height(), height)
	f, coins = collect()
	require.NoError(t, ForEachStoredCoin(snap, f))
	require.NotEmpty(t, coins)
	require.Equal(t, c.free[hash], coins)
	snap.Release()
	require.Equal(t, before, dirState(t, root))
	c.node.close()
}
