// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// TestBulkLoad loads sorted rows while transactions write to another bucket, and
// checks what a crash would leave.
func TestBulkLoad(t *testing.T) {
	const numRows = 1000
	key := func(i int) []byte {
		return binary.BigEndian.AppendUint32(nil, uint32(i))
	}
	value := func(i int) []byte { return bytes.Repeat(key(i), i%5) }
	path := filepath.Join(t.TempDir(), "db")
	idb, err := openDB(path, blockDataNet, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, idb.Close()) }()
	loader := idb.(database.BulkLoader)

	bulk, inner, other := []byte("bulk"), []byte("inner"), []byte("other")
	put := func(i int) error {
		return idb.Update(func(tx database.Tx) error {
			return tx.Metadata().Bucket(other).Put(key(i), key(i))
		})
	}
	require.NoError(t, idb.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(bulk)
		if err != nil {
			return err
		}
		if _, err = b.CreateBucket(inner); err != nil {
			return err
		}
		_, err = tx.Metadata().CreateBucket(other)
		return err
	}))
	require.NoError(t, put(0))

	rows := func(yield func(k, v []byte) bool) {
		// The key and value may change after each row.
		var k, v []byte
		for i := range numRows {
			if i%100 == 0 {
				// Not in this goroutine, as rows must not
				// use the database.
				done := make(chan error)
				go func() { done <- put(i + 1) }()
				require.NoError(t, <-done)
			}
			k, v = append(k[:0], key(i)...), append(v[:0], value(i)...)
			if !yield(k, v) {
				return
			}
		}
	}
	require.NoError(t, loader.BulkLoad([][]byte{bulk, inner}, rows))

	check := func(idb database.DB) {
		require.NoError(t, idb.View(func(tx database.Tx) error {
			i, outer := 0, tx.Metadata().Bucket(bulk)
			err := outer.Bucket(inner).ForEach(func(k, v []byte) error {
				require.Equal(t, key(i), k)
				require.True(t, bytes.Equal(value(i), v))
				i++
				return nil
			})
			require.Equal(t, numRows, i)
			require.Equal(t, key(0), tx.Metadata().Bucket(other).
				Get(key(0)))
			require.NoError(t, outer.ForEach(func(k, _ []byte) error {
				t.Errorf("stray row %x", k)
				return nil
			}))
			return err
		}))
	}
	check(idb)

	// The files have it all already, without a flush.
	copied := filepath.Join(t.TempDir(), "copy")
	require.NoError(t, os.CopyFS(copied, os.DirFS(path)))
	crashed, err := openDB(copied, blockDataNet, false)
	require.NoError(t, err)
	check(crashed)
	require.NoError(t, crashed.Close())

	// Rows may be missing, but not in the wrong order or without a bucket.
	none := func(func(k, v []byte) bool) {}
	require.NoError(t, loader.BulkLoad([][]byte{bulk}, none))
	twice := func(yield func(k, v []byte) bool) {
		for range 2 {
			if !yield(key(1), nil) {
				return
			}
		}
	}
	require.ErrorContains(t, loader.BulkLoad([][]byte{bulk}, twice), "sorted")
	err = loader.BulkLoad([][]byte{bulk, other}, none)
	require.True(t, checkDbError(t, "no bucket", err,
		database.ErrBucketNotFound))
	check(idb)
}

// TestBulkLoadBatches loads more rows than fit into a batch. The tables must not
// overlap, or leveldb would have to merge them. If a load fails, a part from the
// start may be there, but nothing else.
func TestBulkLoadBatches(t *testing.T) {
	const numRows = 5 * bulkLoadBatch / 2 / (1 << 20)
	idb, err := openDB(filepath.Join(t.TempDir(), "db"), blockDataNet, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, idb.Close()) }()
	good, bad := []byte("good"), []byte("bad")
	require.NoError(t, idb.Update(func(tx database.Tx) error {
		_, err := tx.Metadata().CreateBucket(good)
		if err == nil {
			_, err = tx.Metadata().CreateBucket(bad)
		}
		return err
	}))

	key := func(i int) []byte { return fmt.Appendf(nil, "%04d", i) }
	value := func(i int) []byte {
		return bytes.Repeat([]byte{byte(i)}, 1<<20-i)
	}
	load := func(bucket []byte, last []byte) error {
		return idb.(database.BulkLoader).BulkLoad([][]byte{bucket},
			func(yield func(k, v []byte) bool) {
				for i := range numRows {
					if !yield(key(i), value(i)) {
						return
					}
				}
				yield(last, nil)
			})
	}
	count := func(bucket []byte) int {
		n := 0
		require.NoError(t, idb.View(func(tx database.Tx) error {
			b := tx.Metadata().Bucket(bucket)
			return b.ForEach(func(k, v []byte) error {
				if string(k) == "last" {
					return nil
				}
				require.Equal(t, key(n), k)
				require.True(t, bytes.Equal(value(n), v))
				n++
				return nil
			})
		}))

		return n
	}

	require.NoError(t, load(good, []byte("last")))
	require.Equal(t, numRows, count(good))
	tables, err := idb.(*db).cache.ldb.GetProperty("leveldb.sstables")
	require.NoError(t, err)
	type span struct{ first, last string }
	var spans []span
	row := regexp.MustCompile(`(\d{4}|last),v\d+"`)
	for line := range strings.Lines(tables) {
		if keys := row.FindAllStringSubmatch(line, -1); len(keys) == 2 {
			spans = append(spans, span{keys[0][1], keys[1][1]})
		}
	}
	require.Greater(t, len(spans), 3, tables)
	slices.SortFunc(spans, func(a, b span) int {
		return strings.Compare(a.first, b.first)
	})
	for i := range spans[1:] {
		require.Less(t, spans[i].last, spans[i+1].first, tables)
	}

	require.ErrorContains(t, load(bad, key(0)), "sorted")
	n := count(bad)
	require.Positive(t, n)
	require.Less(t, n, numRows)
}

// TestBulkLoadClose closes the database while a load begins and a writer waits.
func TestBulkLoadClose(t *testing.T) {
	for range 100 {
		idb, err := openDB(filepath.Join(t.TempDir(), "db"), blockDataNet, true)
		require.NoError(t, err)
		put := func(tx database.Tx) error {
			return tx.Metadata().Put([]byte("key"), nil)
		}
		require.NoError(t, idb.Update(put))

		var wg sync.WaitGroup
		wg.Go(func() {
			for idb.Update(put) == nil {
			}
		})
		wg.Go(func() {
			none := func(func(k, v []byte) bool) {}
			for idb.(database.BulkLoader).BulkLoad(nil, none) == nil {
			}
		})
		time.Sleep(time.Duration(rand.IntN(1000)) * time.Microsecond)
		wg.Go(func() { _ = idb.Close() })

		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("deadlock")
		}
	}
}
