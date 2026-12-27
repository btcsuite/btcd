package ffldb

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// snapshotTestDB opens a small real database for snapshot lifecycle tests.
func snapshotTestDB(t *testing.T) *db {
	t.Helper()
	handle, err := openDB(filepath.Join(t.TempDir(), "db"), wire.MainNet, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Close() })
	return handle.(*db)
}

// flushSnapshotTestDB exercises the production flush with its required write lock.
func flushSnapshotTestDB(t *testing.T, d *db) {
	t.Helper()
	d.writeLock.Lock()
	err := d.cache.flush()
	d.writeLock.Unlock()
	require.NoError(t, err)
}

// assertSnapshotValues checks additions, updates and deletions through the public transaction API.
func assertSnapshotValues(t *testing.T, tx database.Tx, added, updated, deleted string) {
	t.Helper()
	for _, test := range []struct{ key, value string }{{"added", added}, {"updated", updated}, {"deleted", deleted}} {
		got := tx.Metadata().Get([]byte(test.key))
		require.Equal(t, test.value, string(got), test.key)
	}
}

// TestSnapshotRetainsCachedGeneration checks old and cached snapshots survive a flush without changing.
func TestSnapshotRetainsCachedGeneration(t *testing.T) {
	d := snapshotTestDB(t)
	require.NoError(t, d.Update(func(tx database.Tx) error {
		if err := tx.Metadata().Put([]byte("updated"), []byte("old")); err != nil {
			return err
		}
		return tx.Metadata().Put([]byte("deleted"), []byte("present"))
	}))
	flushSnapshotTestDB(t, d)
	old, err := d.Begin(false)
	require.NoError(t, err)
	defer func() { _ = old.Rollback() }()
	require.NoError(t, d.Update(func(tx database.Tx) error {
		if err := tx.Metadata().Put([]byte("added"), []byte("new")); err != nil {
			return err
		}
		if err := tx.Metadata().Put([]byte("updated"), []byte("new")); err != nil {
			return err
		}
		return tx.Metadata().Delete([]byte("deleted"))
	}))
	cached, err := d.Begin(false)
	require.NoError(t, err)
	defer func() { _ = cached.Rollback() }()
	assertSnapshotValues(t, old, "", "old", "present")
	assertSnapshotValues(t, cached, "new", "new", "")
	flushSnapshotTestDB(t, d)
	assertSnapshotValues(t, old, "", "old", "present")
	assertSnapshotValues(t, cached, "new", "new", "")
	require.NoError(t, d.View(func(tx database.Tx) error { assertSnapshotValues(t, tx, "new", "new", ""); return nil }))
}

// TestSnapshotErrorUnlocksCache checks an underlying database error releases the cache read lock.
func TestSnapshotErrorUnlocksCache(t *testing.T) {
	d := snapshotTestDB(t)
	require.NoError(t, d.cache.ldb.Close())
	snapshot, err := d.cache.Snapshot()
	require.Error(t, err)
	require.Nil(t, snapshot)
	locked := d.cache.cacheLock.TryLock()
	require.True(t, locked, "failed snapshot leaked the cache read lock")
	if locked {
		d.cache.cacheLock.Unlock()
	}
}
