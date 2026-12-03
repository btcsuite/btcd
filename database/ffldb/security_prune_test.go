// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"errors"
	"os"
	"testing"

	"github.com/btcsuite/btcd/database"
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
		_, err := dbTx.PruneBlocks(3 * uint64(store.maxBlockFileSize))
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
