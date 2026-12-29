// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestConvertCoins converts the UTXO set of a chain's database, and checks that a
// set that isn't usable, or is different, is refused.
func TestConvertCoins(t *testing.T) {
	chain, teardown, err := chainSetup(
		"convertcoins", &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	defer teardown()

	put := func(db database.DB, op wire.OutPoint, value int64, size int) {
		script := make([]byte, size)
		script[0] = byte(size)
		require.NoError(t, db.Update(func(dbTx database.Tx) error {
			return dbPutUtxoEntry(
				dbTx.Metadata().Bucket(utxoSetBucketName), op,
				&UtxoEntry{
					amount: value, pkScript: script,
					blockHeight: int32(value),
				},
			)
		}))
	}
	const n = 10_000
	db := chain.db
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	for i := range n {
		// Indexes of one to five bytes, and a script larger than a page.
		op := wire.OutPoint{
			Hash:  chainhash.HashH([]byte{byte(i), byte(i >> 8)}),
			Index: uint32(1)<<(i%32) - uint32(i%2),
		}
		size := 1 + i%80
		if i%1000 == 0 {
			size = 9_000
		}
		put(db, op, int64(i), size)
	}

	dir := filepath.Join(t.TempDir(), "coins")
	require.NoError(t, ConvertCoins(db, dir, nil))
	require.ErrorIs(t, ConvertCoins(db, dir, nil), coinstore.ErrExists)
	store, err := coinstore.Open(dir, coinstore.DefaultOptions())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	height, hash := store.Tip()
	require.Zero(t, height)
	require.Equal(t, *chaincfg.RegressionNetParams.GenesisHash, hash)
	got, err := VerifyCoins(db, store)
	require.NoError(t, err)
	require.Equal(t, n, got)

	// One more coin in the database, and one more in the store.
	extra := wire.OutPoint{Index: 5}
	put(db, extra, 1, 1)
	_, err = VerifyCoins(db, store)
	require.ErrorContains(t, err, "differs")
	require.NoError(t, db.Update(func(dbTx database.Tx) error {
		return dbDeleteUtxoEntry(
			dbTx.Metadata().Bucket(utxoSetBucketName), extra,
		)
	}))
	_, err = VerifyCoins(db, store)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(dbTx database.Tx) error {
		return dbDeleteUtxoEntry(
			dbTx.Metadata().Bucket(utxoSetBucketName),
			wire.OutPoint{Hash: chainhash.HashH([]byte{1, 0}), Index: 1},
		)
	}))
	_, err = VerifyCoins(db, store)
	require.ErrorContains(t, err, "the store has 10000 coins")

	// A set that is being rebuilt can't be converted.
	require.NoError(t, db.Update(func(dbTx database.Tx) error {
		return dbTx.Metadata().Put(
			utxoStateConsistencyKeyName, []byte(utxoClearing),
		)
	}))
	err = ConvertCoins(db, filepath.Join(t.TempDir(), "x"), nil)
	require.ErrorContains(t, err, "not usable")
}
