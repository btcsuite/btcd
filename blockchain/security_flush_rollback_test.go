package blockchain

import (
	"bytes"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

type failConsistencyPutDB struct {
	database.DB
	armed bool
	fired bool
}

func (db *failConsistencyPutDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		return fn(&failConsistencyPutTx{Tx: tx, db: db})
	})
}

type failConsistencyPutTx struct {
	database.Tx
	db *failConsistencyPutDB
}

func (tx *failConsistencyPutTx) Metadata() database.Bucket {
	return &failConsistencyPutBucket{
		wrappedBucket: tx.Tx.Metadata(), db: tx.db,
	}
}

type wrappedBucket = database.Bucket

type failConsistencyPutBucket struct {
	wrappedBucket
	db *failConsistencyPutDB
}

func (bucket *failConsistencyPutBucket) Put(key, value []byte) error {
	if bucket.db.armed && bytes.Equal(key, utxoStateConsistencyKeyName) {
		bucket.db.armed = false
		bucket.db.fired = true
		return errors.New("injected consistency write failure")
	}
	return bucket.wrappedBucket.Put(key, value)
}

func diskUtxoEntry(t *testing.T, db database.DB, outpoint wire.OutPoint) *UtxoEntry {
	t.Helper()
	var entry *UtxoEntry
	err := db.View(func(tx database.Tx) error {
		var err error
		entry, err = dbFetchUtxoEntry(
			tx, tx.Metadata().Bucket(utxoSetBucketName), outpoint,
		)
		return err
	})
	require.NoError(t, err)
	return entry
}

// TestFailedFlushRetainsUtxos checks that a rolled-back database transaction
// cannot make the next flush certify a missing output as consistent.
func TestFailedFlushRetainsUtxos(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)
	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	block, _, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)
	_, orphan, err := chain.ProcessBlock(block, BFNone)
	require.NoError(t, err)
	require.False(t, orphan)
	outpoint := wire.OutPoint{Hash: block.MsgBlock().Transactions[0].TxHash()}
	require.Greater(t, chain.utxoCache.cachedEntries.length(), 0)
	require.Nil(t, diskUtxoEntry(t, chain.db, outpoint))

	failingDB := &failConsistencyPutDB{DB: chain.db, armed: true}
	chain.db = failingDB
	chain.utxoCache.db = failingDB
	err = chain.FlushUtxoCache(FlushRequired)
	require.ErrorContains(t, err, "injected consistency write failure")
	require.True(t, failingDB.fired)
	require.Nil(t, diskUtxoEntry(t, failingDB, outpoint))

	// The transient failure clears, so the next flush must persist the
	// output before marking the tip's UTXO state consistent.
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NotNil(t, diskUtxoEntry(t, failingDB, outpoint))
	require.NoError(t, assertConsistencyState(chain, block.Hash()))
}
