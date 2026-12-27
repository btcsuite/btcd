// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/fullblocktests"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// dumpCfIndex returns all entries of the filter index, and its tip.
func dumpCfIndex(t *testing.T, db database.DB) map[string]string {
	entries := make(map[string]string)
	require.NoError(t, db.View(func(dbTx database.Tx) error {
		parent := dbTx.Metadata().Bucket(cfIndexParentBucketKey)
		for _, keys := range [][][]byte{
			cfIndexKeys, cfHeaderKeys, cfHashKeys,
		} {
			err := parent.Bucket(keys[0]).ForEach(func(k, v []byte) error {
				entries[string(keys[0])+string(k)] = string(v)
				return nil
			})
			require.NoError(t, err)
		}
		tips := dbTx.Metadata().Bucket(indexTipsBucketName)
		entries["tip"] = string(tips.Get(cfIndexParentBucketKey))

		return nil
	}))

	return entries
}

// stoppingChain fails at a height, or calls stop there if that is set.
type stoppingChain struct {
	blockScripts
	height int32
	stop   func()
}

var errStop = errors.New("stopped")

func (c *stoppingChain) FetchBlockScripts(height int32) (
	*blockchain.BlockScripts, error) {

	if height == c.height {
		if c.stop == nil {
			return nil, errStop
		}
		c.stop()
	}

	return c.blockScripts.FetchBlockScripts(height)
}

// TestCfIndexCatchUp checks that catching up leaves the same entries as connecting
// every block, also in several steps and after errors.
func TestCfIndexCatchUp(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	open := func(name string) database.DB {
		db, err := database.Create(
			"ffldb", filepath.Join(t.TempDir(), name), params.Net,
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })

		return db
	}
	load := func(db database.DB, indexed bool) *blockchain.BlockChain {
		cfg := &blockchain.Config{
			DB: db, ChainParams: params,
			TimeSource: blockchain.NewMedianTime(),
			SigCache:   txscript.NewSigCache(1000),
		}
		if indexed {
			cfg.IndexManager = NewManager(
				db, []Indexer{NewCfIndex(db, params)},
			)
		}
		chain, err := blockchain.New(cfg)
		require.NoError(t, err)

		return chain
	}

	// The first database has the index from the start, the second none.
	tests, err := fullblocktests.Generate(false)
	require.NoError(t, err)
	wantDB, db := open("want"), open("db")
	want, chain := load(wantDB, true), load(db, false)
	for _, group := range tests {
		for _, item := range group {
			tst, ok := item.(fullblocktests.AcceptedBlock)
			if !ok {
				continue
			}
			for _, c := range []*blockchain.BlockChain{want, chain} {
				_, _, err := c.ProcessBlock(
					btcutil.NewBlock(tst.Block),
					blockchain.BFNone,
				)
				require.NoError(t, err)
			}
		}
	}
	tip := chain.BestSnapshot().Height
	require.Equal(t, want.BestSnapshot().Hash, chain.BestSnapshot().Hash)
	const batch = 10
	require.Greater(t, tip, int32(3*batch))

	// Filters of blocks that left the main chain are removed.
	expected := dumpCfIndex(t, wantDB)
	require.Len(t, expected, 3*int(tip+1)+1)

	fresh := func() *CfIndex {
		if CfIndexInitialized(db) {
			require.NoError(t, DropCfIndex(db, nil))
		}
		idx := NewCfIndex(db, params)
		idx.batch = batch
		m := NewManager(db, []Indexer{idx})
		require.NoError(t, db.Update(func(dbTx database.Tx) error {
			_, err := dbTx.Metadata().CreateBucketIfNotExists(
				indexTipsBucketName,
			)
			require.NoError(t, err)

			return m.maybeCreateIndexes(dbTx)
		}))

		return idx
	}
	goroutines := runtime.NumGoroutine()

	t.Run("in one go", func(t *testing.T) {
		require.NoError(t, fresh().catchUp(chain, tip, nil))
		require.Equal(t, expected, dumpCfIndex(t, db))
	})
	t.Run("in steps", func(t *testing.T) {
		idx := fresh()
		for _, h := range []int32{0, 1, 1, 7, tip - 1, tip} {
			require.NoError(t, idx.catchUp(chain, h, nil))
		}
		require.Equal(t, expected, dumpCfIndex(t, db))
	})
	t.Run("errors", func(t *testing.T) {
		idx := fresh()
		for _, h := range []int32{0, 5, batch, batch + 3, tip} {
			c := &stoppingChain{blockScripts: chain, height: h}
			require.ErrorIs(t, idx.catchUp(c, tip, nil), errStop)
		}
		require.NoError(t, idx.catchUp(chain, tip, nil))
		require.Equal(t, expected, dumpCfIndex(t, db))
	})
	t.Run("interrupt", func(t *testing.T) {
		idx := fresh()
		interrupt := make(chan struct{})
		c := &stoppingChain{
			blockScripts: chain, height: 3,
			stop: func() { close(interrupt) },
		}
		err := idx.catchUp(c, tip, interrupt)
		require.ErrorIs(t, err, errInterruptRequested)
		require.NoError(t, idx.catchUp(chain, tip, nil))
		require.Equal(t, expected, dumpCfIndex(t, db))
	})
	t.Run("other chain", func(t *testing.T) {
		idx := fresh()
		require.NoError(t, idx.catchUp(chain, 5, nil))
		require.NoError(t, db.Update(func(dbTx database.Tx) error {
			err := dbStoreFilterIdxEntry(
				dbTx, cfHeaderKeys[0], &chainhash.Hash{9},
				make([]byte, chainhash.HashSize),
			)
			require.NoError(t, err)

			return dbPutIndexerTip(
				dbTx, idx.Key(), &chainhash.Hash{9}, 5,
			)
		}))
		var wrong AssertError
		require.ErrorAs(t, idx.catchUp(chain, tip, nil), &wrong)
	})

	// Nothing may read the database after catchUp returns. The goroutines that
	// did may take a moment to be gone.
	for range 100 {
		if runtime.NumGoroutine() <= goroutines {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), goroutines)

	t.Run("index manager", func(t *testing.T) {
		require.NoError(t, DropCfIndex(db, nil))
		load(db, true)
		require.Equal(t, expected, dumpCfIndex(t, db))
	})
}
