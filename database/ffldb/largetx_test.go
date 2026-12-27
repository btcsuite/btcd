// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestLargeTransaction ensures that a transaction that doesn't fit into the cache
// goes to disk without a detour, after the ones before it.
func TestLargeTransaction(t *testing.T) {
	path := t.TempDir()
	idb, err := openDB(path+"/db", wire.MainNet, true)
	require.NoError(t, err)
	defer func() { _ = idb.Close() }()
	cache := idb.(*db).cache
	cache.maxSize = 30_000

	put := func(size int, keys ...string) {
		t.Helper()
		err := idb.Update(func(tx database.Tx) error {
			for _, key := range keys {
				err := tx.Metadata().Put([]byte(key),
					make([]byte, size))
				if err != nil {
					return err
				}
			}
			return tx.Metadata().Delete([]byte("removed"))
		})
		require.NoError(t, err)
	}
	onDisk := func(key string) bool {
		ok, err := cache.ldb.Has(
			bucketizedKey(metadataBucketID, []byte(key)), nil)
		require.NoError(t, err)
		return ok
	}

	put(10, "small")
	require.False(t, onDisk("small"))
	require.NotZero(t, cache.cachedKeys.Len())

	put(15_000, "large 1", "large 2")
	for _, key := range []string{"small", "large 1", "large 2"} {
		require.True(t, onDisk(key))
	}
	require.Zero(t, cache.cachedKeys.Len())
	require.Zero(t, cache.cachedRemove.Len())
}
