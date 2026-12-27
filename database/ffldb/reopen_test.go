// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// TestReadDuringFirstWrite reads from the last block file while the first write
// after a restart opens it. It is meant for the race detector.
func TestReadDuringFirstWrite(t *testing.T) {
	blocks, err := loadBlocks(t, blockDataFile, blockDataNet)
	require.NoError(t, err)
	path := t.TempDir()
	idb, err := openDB(path, blockDataNet, true)
	require.NoError(t, err)
	store := func(i int) error {
		return idb.Update(func(tx database.Tx) error {
			return tx.StoreBlock(blocks[i])
		})
	}
	require.NoError(t, store(0))

	for i := 1; i < 10; i++ {
		require.NoError(t, idb.Close())
		idb, err = openDB(path, blockDataNet, false)
		require.NoError(t, err)

		done := make(chan error)
		go func() { done <- store(i) }()
		for range 20 {
			require.NoError(t, idb.View(func(tx database.Tx) error {
				_, err := tx.FetchBlock(blocks[0].Hash())
				return err
			}))
		}
		require.NoError(t, <-done)
	}
	require.NoError(t, idb.Close())
}
