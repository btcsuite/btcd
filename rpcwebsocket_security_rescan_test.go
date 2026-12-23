package main

import (
	"errors"
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/stretchr/testify/require"
)

// missingBlockDB models a pruned best-chain block after chain initialization.
type missingBlockDB struct {
	database.DB
	missing atomic.Bool
	fetches atomic.Int32
}

// View wraps the transaction so block data can disappear while the index remains.
func (d *missingBlockDB) View(fn func(database.Tx) error) error {
	return d.DB.View(func(tx database.Tx) error {
		return fn(&missingBlockTx{Tx: tx, db: d})
	})
}

type missingBlockTx struct {
	database.Tx
	db *missingBlockDB
}

// FetchBlock returns the same missing-block error as a pruned ffldb block.
func (tx *missingBlockTx) FetchBlock(hash *chainhash.Hash) ([]byte, error) {
	if tx.db.missing.Load() {
		if tx.db.fetches.Add(1) > 3 {
			return nil, errors.New("too many retries")
		}
		return nil, database.Error{ErrorCode: database.ErrBlockNotFound}
	}
	return tx.Tx.FetchBlock(hash)
}

// TestRescanPrunedBestChainBlockDoesNotRetry checks that a missing block body
// cannot make an unlimited rescan retry the same best-chain hash.
func TestRescanPrunedBestChainBlockDoesNotRetry(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "ffldb"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	pruned := &missingBlockDB{DB: db}
	chain, err := blockchain.New(&blockchain.Config{
		DB:          pruned,
		ChainParams: params,
		TimeSource:  blockchain.NewMedianTime(),
	})
	require.NoError(t, err)
	require.True(t, chain.MainChainHasBlock(params.GenesisHash))
	pruned.missing.Store(true)

	for _, maxBlock := range []int32{math.MaxInt32, 1} {
		pruned.fetches.Store(0)
		_, _, err = scanBlockChunks(nil, &btcjson.RescanCmd{}, nil,
			0, maxBlock, chain)
		requireRPCErrorCode(t, err, btcjson.ErrRPCDatabase)
		require.EqualValues(t, 1, pruned.fetches.Load())
	}
}
