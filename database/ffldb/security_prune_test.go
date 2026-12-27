// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// TestPruneRemovesOpenFileFromLRU checks the file state after a committed
// prune of a block file that was open for reads.
func TestPruneRemovesOpenFileFromLRU(t *testing.T) {
	idb, err := openDB(t.TempDir(), blockDataNet, true)
	if err != nil {
		t.Fatal(err)
	}
	defer idb.Close()

	store := idb.(*db).store
	store.maxBlockFileSize = 2048
	blocks, err := loadBlocks(t, blockDataFile, blockDataNet)
	if err != nil {
		t.Fatal(err)
	}
	err = idb.Update(func(dbTx database.Tx) error {
		for _, block := range blocks {
			if err := dbTx.StoreBlock(block); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	err = idb.View(func(dbTx database.Tx) error {
		_, err := dbTx.FetchBlock(blocks[0].Hash())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.openBlockFiles[0]; !ok {
		t.Fatal("the first block file was not open before pruning")
	}

	err = idb.Update(func(dbTx database.Tx) error {
		_, err := dbTx.PruneBlocks(3*uint64(store.maxBlockFileSize), nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(blockFilePath(store.basePath, 0)); !errors.Is(err, os.ErrNotExist) {

		t.Fatalf("pruned block file still exists: %v", err)
	}
	if _, ok := store.openBlockFiles[0]; ok {
		t.Fatal("pruned block file remains open")
	}
	if _, ok := store.fileNumToLRUElem[0]; ok {
		t.Fatal("pruned block file remains in the LRU lookup")
	}
	for elem := store.openBlocksLRU.Front(); elem != nil; elem = elem.Next() {
		if elem.Value.(uint32) == 0 {
			t.Fatal("pruned block file remains in the LRU list")
		}
	}
}

// TestPruneRetainsRecentChainFile checks that pruning stops before a block
// file containing a protected best-chain block, even above the byte target.
func TestPruneRetainsRecentChainFile(t *testing.T) {
	idb, err := openDB(t.TempDir(), blockDataNet, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, idb.Close()) })

	store := idb.(*db).store
	store.maxBlockFileSize = 2048
	blocks, err := loadBlocks(t, blockDataFile, blockDataNet)
	require.NoError(t, err)
	require.NoError(t, idb.Update(func(tx database.Tx) error {
		for _, block := range blocks {
			if err := tx.StoreBlock(block); err != nil {
				return err
			}
		}
		return nil
	}))

	first, last, _, err := scanBlockFiles(store.basePath)
	require.NoError(t, err)
	require.GreaterOrEqual(t, last-first, 3)
	retainFile := uint32(last - 2)
	var retainHash chainhash.Hash
	var found bool
	require.NoError(t, idb.View(func(dbTx database.Tx) error {
		tx := dbTx.(*transaction)
		for _, block := range blocks {
			serialized := tx.blockIdxBucket.Get(block.Hash()[:])
			if deserializeBlockLoc(serialized).blockFileNum == retainFile {
				retainHash = *block.Hash()
				found = true
				break
			}
		}
		return nil
	}))
	require.True(t, found)

	target := 2 * uint64(store.maxBlockFileSize)
	missing := []chainhash.Hash{{0x42}, {0x43}}
	require.NoError(t, idb.Update(func(tx database.Tx) error {
		_, err := tx.PruneBlocks(target, missing)
		return err
	}))
	unchangedFirst, _, _, err := scanBlockFiles(store.basePath)
	require.NoError(t, err)
	require.Equal(t, first, unchangedFirst)

	require.NoError(t, idb.Update(func(tx database.Tx) error {
		// The order doesn't matter, only the file.
		newest := *blocks[len(blocks)-1].Hash()
		_, err := tx.PruneBlocks(target,
			[]chainhash.Hash{newest, {0x42}, retainHash, newest})
		return err
	}))
	first, _, _, err = scanBlockFiles(store.basePath)
	require.NoError(t, err)
	require.Equal(t, retainFile, uint32(first))
	require.NoError(t, idb.View(func(tx database.Tx) error {
		have, err := tx.HasBlock(&retainHash)
		require.True(t, have)
		return err
	}))

	require.NoError(t, idb.Update(func(tx database.Tx) error {
		_, err := tx.PruneBlocks(target, nil)
		return err
	}))
	require.NoError(t, idb.View(func(tx database.Tx) error {
		have, err := tx.HasBlock(&retainHash)
		require.False(t, have)
		return err
	}))
}

// syncedFile notes whether it was closed with bytes that were never synced.
type syncedFile struct {
	filer
	dirty bool
	lost  *int
}

func (f *syncedFile) WriteAt(b []byte, offset int64) (int, error) {
	f.dirty = true
	return f.filer.WriteAt(b, offset)
}

func (f *syncedFile) Sync() error {
	f.dirty = false
	return f.filer.Sync()
}

func (f *syncedFile) Close() error {
	if f.dirty {
		*f.lost++
	}
	return f.filer.Close()
}

// TestPruneCrash checks what a crash leaves right after pruning. No location of
// a block in a deleted file may come back, and all full files must be synced.
func TestPruneCrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	idb, err := openDB(path, blockDataNet, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, idb.Close()) }()
	store := idb.(*db).store
	store.maxBlockFileSize = 2048
	lost, open := 0, store.openWriteFileFunc
	store.openWriteFileFunc = func(fileNum uint32) (filer, error) {
		file, err := open(fileNum)
		return &syncedFile{filer: file, lost: &lost}, err
	}
	blocks, err := loadBlocks(t, blockDataFile, blockDataNet)
	require.NoError(t, err)
	require.NoError(t, idb.Update(func(tx database.Tx) error {
		for _, block := range blocks {
			if err := tx.StoreBlock(block); err != nil {
				return err
			}
		}
		return nil
	}))
	require.Zero(t, lost)
	require.NoError(t, idb.(*db).cache.flush())
	var deleted []chainhash.Hash
	require.NoError(t, idb.Update(func(tx database.Tx) error {
		deleted, err = tx.PruneBlocks(3*2048, nil)
		return err
	}))
	require.NotEmpty(t, deleted)

	copied := filepath.Join(t.TempDir(), "copy")
	require.NoError(t, os.CopyFS(copied, os.DirFS(path)))
	crashed, err := openDB(copied, blockDataNet, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, crashed.Close()) }()
	require.NoError(t, crashed.View(func(tx database.Tx) error {
		has, err := tx.HasBlocks(deleted)
		require.NotContains(t, has, true)
		return err
	}))
}
