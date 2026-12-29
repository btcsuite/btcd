// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

type pruneRetentionDB struct {
	database.DB
	retained [][]chainhash.Hash
}

func (d *pruneRetentionDB) Update(fn func(database.Tx) error) error {
	return d.DB.Update(func(tx database.Tx) error {
		return fn(&pruneRetentionTx{Tx: tx, db: d})
	})
}

type pruneRetentionTx struct {
	database.Tx
	db *pruneRetentionDB
}

func (tx *pruneRetentionTx) PruneBlocks(target uint64,
	retain []chainhash.Hash) ([]chainhash.Hash, error) {

	tx.db.retained = append(tx.db.retained, retain)
	return tx.Tx.PruneBlocks(target, retain)
}

// TestPruneKeepsRecentBestChain checks the blocks that the database must keep as
// the best chain crosses the 288-block retention window.
func TestPruneKeepsRecentBestChain(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)
	db := &pruneRetentionDB{DB: chain.db}
	chain.db = db
	chain.pruneTarget = 1 << 30

	prev := btcutil.NewBlock(params.GenesisBlock)
	prev.SetHeight(0)
	var blockAtHeight [290]*btcutil.Block
	blockAtHeight[0] = prev
	for height := 1; height <= 289; height++ {
		block, _, err := newBlock(chain, prev, nil)
		require.NoError(t, err)
		_, orphan, err := chain.ProcessBlock(block, BFNone)
		require.NoError(t, err)
		require.False(t, orphan)
		blockAtHeight[height] = block
		prev = block
	}
	require.Len(t, db.retained, 289)
	for _, height := range []int{1, 287, 288, 289} {
		oldest := height - minPruneBlocksToKeep + 1
		if oldest < 0 {
			oldest = 0
		}
		var want []chainhash.Hash
		for h := oldest; h <= height; h++ {
			want = append(want, *blockAtHeight[h].Hash())
		}
		require.ElementsMatch(t, want, db.retained[height-1])
	}
}
