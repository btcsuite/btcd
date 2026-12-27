// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

var dataBucket = []byte("values")

// tailFile knows how much of a file must survive a crash.
type tailFile struct {
	filer
	path   string
	synced map[string]int64
}

func (f *tailFile) Sync() error {
	// What is written meanwhile may be missing.
	info, err := os.Stat(f.path)
	if err != nil {
		return err
	}
	if err := f.filer.Sync(); err != nil {
		return err
	}
	f.synced[filepath.Base(f.path)] = info.Size()

	return nil
}

func (f *tailFile) Truncate(size int64) error {
	name := filepath.Base(f.path)
	f.synced[name] = min(f.synced[name], size)

	return f.filer.Truncate(size)
}

// openData opens a database with small data files.
func openData(t *testing.T, path string, create bool,
	synced map[string]int64) *db {

	t.Helper()
	opened, err := openDB(path, blockDataNet, create)
	require.NoError(t, err)
	pdb := opened.(*db)
	pdb.data.maxBlockFileSize, pdb.data.syncAhead = 4096, 1000
	if synced != nil {
		open := pdb.data.openWriteFileFunc
		pdb.data.openWriteFileFunc = func(n uint32) (filer, error) {
			file, err := open(n)
			if err != nil {
				return nil, err
			}

			return &tailFile{filer: file, synced: synced,
				path: flatFilePath(path, dataFileExtension, n)}, nil
		}
	}

	return pdb
}

// readData returns all values, and reads each of them.
func readData(t *testing.T, pdb *db) map[string]string {
	t.Helper()
	values := make(map[string]string)
	require.NoError(t, pdb.View(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(dataBucket)
		if b == nil {
			return nil
		}

		return b.ForEach(func(k, _ []byte) error {
			value, err := tx.(database.FileValues).GetFromFile(b, k)
			values[string(k)] = string(value)

			return err
		})
	}))

	return values
}

// TestFileValues checks what a transaction and those after it see.
func TestFileValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	pdb := openData(t, path, true, nil)
	require.Empty(t, dataFiles(t, path))
	stop := errors.New("stop")
	update := func(want error, f func(database.FileValues, database.Bucket)) {
		t.Helper()
		err := pdb.Update(func(tx database.Tx) error {
			b, err := tx.Metadata().CreateBucketIfNotExists(dataBucket)
			require.NoError(t, err)
			f(tx.(database.FileValues), b)

			return want
		})
		require.ErrorIs(t, err, want)
	}
	get := func(tx database.FileValues, b database.Bucket, key string) string {
		t.Helper()
		value, err := tx.GetFromFile(b, []byte(key))
		require.NoError(t, err)
		if value == nil {
			return "none"
		}

		return string(value)
	}
	key := func(s string) []byte { return []byte(s) }

	update(nil, func(tx database.FileValues, b database.Bucket) {
		require.Equal(t, "none", get(tx, b, "a"))
		require.NoError(t, tx.PutInFile(b, key("a"), key("1")))
		require.Equal(t, "1", get(tx, b, "a"))
		require.NoError(t, tx.PutInFile(b, key("a"), key("2")))
		require.NoError(t, tx.PutInFile(b, key("b"), key("3")))
		require.NoError(t, tx.PutInFile(b, key("c"), []byte{}))
		require.NoError(t, b.Delete(key("b")))
		require.Equal(t, "none", get(tx, b, "b"))
		require.Error(t, tx.PutInFile(b, nil, key("x")))
	})
	want := map[string]string{"a": "2", "c": ""}
	require.Equal(t, want, readData(t, pdb))

	// Nothing is left of a transaction that fails.
	update(stop, func(tx database.FileValues, b database.Bucket) {
		require.NoError(t, tx.PutInFile(b, key("a"), key("9")))
		require.NoError(t, b.Delete(key("c")))
	})
	require.Equal(t, want, readData(t, pdb))

	// Nor of one that can't write its last value.
	_, before := pdb.data.position()
	broken := pdb.data.openWriteFileFunc
	pdb.data.openWriteFileFunc = func(uint32) (filer, error) {
		return nil, stop
	}
	err := pdb.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(dataBucket)
		files := tx.(database.FileValues)
		require.NoError(t, files.PutInFile(b, key("d"), key("4")))

		return files.PutInFile(b, key("e"), make([]byte, 4080))
	})
	require.ErrorIs(t, err, stop)
	pdb.data.openWriteFileFunc = broken
	_, after := pdb.data.position()
	require.Equal(t, before, after)
	require.Equal(t, want, readData(t, pdb))

	require.NoError(t, pdb.Close())
	pdb = openData(t, path, false, nil)
	require.Equal(t, want, readData(t, pdb))

	// Buckets of other transactions and read-only ones are refused.
	require.NoError(t, pdb.View(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(dataBucket)
		files := tx.(database.FileValues)
		require.Error(t, files.PutInFile(b, key("a"), key("1")))
		require.Error(t, files.PruneFiles(b))
		update(nil, func(tx database.FileValues, _ database.Bucket) {
			require.Error(t, tx.PutInFile(b, key("a"), key("1")))
		})

		return nil
	}))

	// A changed byte is noticed.
	require.NoError(t, pdb.Close())
	file := flatFilePath(path, dataFileExtension, 0)
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	raw[8] ^= 1
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	pdb = openData(t, path, false, nil)
	defer func() { require.NoError(t, pdb.Close()) }()
	require.NoError(t, pdb.View(func(tx database.Tx) error {
		_, err := tx.(database.FileValues).GetFromFile(
			tx.Metadata().Bucket(dataBucket), key("a"),
		)
		var dbErr database.Error
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)

		return nil
	}))
}

// copyQuiet returns a copy of a directory from a moment in which leveldb didn't change
// it in the background.
func copyQuiet(t *testing.T, path string) string {
	t.Helper()
	list := func() string {
		var s strings.Builder
		err := filepath.WalkDir(path, func(name string, d fs.DirEntry,
			err error) error {

			if err != nil {
				return err
			}
			info, err := d.Info()
			if err == nil {
				fmt.Fprintln(&s, name, info.Size(), info.ModTime())
			}

			return err
		})
		if err != nil {
			return err.Error()
		}

		return s.String()
	}
	for {
		before := list()
		copied := filepath.Join(t.TempDir(), "copy")
		err := os.CopyFS(copied, os.DirFS(path))
		if err == nil && list() == before {
			return copied
		}
	}
}

func dataFiles(t *testing.T, path string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(path, "*"+dataFileExtension))
	require.NoError(t, err)

	return files
}

// TestFileValuesCrash cuts the power after random transactions. Everything that went
// to leveldb survives, and of the data files only what was synced for sure. Then the
// database must have the state after one of the transactions, at least the last one that
// was flushed, with all values.
func TestFileValuesCrash(t *testing.T) {
	rng := rand.New(rand.NewPCG(31, 32))
	path := filepath.Join(t.TempDir(), "db")
	synced := make(map[string]int64)
	pdb := openData(t, path, true, synced)
	defer func() { require.NoError(t, pdb.Close()) }()
	states := []map[string]string{{}}
	flushed, deleted := 0, 0
	for i := range 250 {
		state := maps.Clone(states[len(states)-1])
		require.NoError(t, pdb.Update(func(tx database.Tx) error {
			b, err := tx.Metadata().CreateBucketIfNotExists(dataBucket)
			require.NoError(t, err)
			files := tx.(database.FileValues)
			for range rng.IntN(6) {
				key := fmt.Sprintf("key%d", i+rng.IntN(20))
				value := make([]byte, rng.IntN(900))
				for j := range value {
					value[j] = byte(rng.Uint32())
				}
				require.NoError(t, files.PutInFile(b, []byte(key), value))
				state[key] = string(value)
			}

			// The oldest go, as with pruning.
			for key := range state {
				var n int
				_, err := fmt.Sscanf(key, "key%d", &n)
				require.NoError(t, err)
				if n < i-30 || rng.IntN(20) == 0 {
					require.NoError(t, b.Delete([]byte(key)))
					delete(state, key)
				}
			}
			if rng.IntN(4) > 0 {
				return nil
			}
			before := len(dataFiles(t, path))
			err = files.PruneFiles(b)
			if n := len(tx.(*transaction).pendingDelData); n > 0 {
				require.Less(t, n, before)
				deleted += n
				flushed = len(states)
			}

			return err
		}))
		states = append(states, state)
		if rng.IntN(5) == 0 {
			require.NoError(t, pdb.Flush())
			flushed = len(states) - 1
		}
		require.Equal(t, state, readData(t, pdb))
		if rng.IntN(3) > 0 {
			continue
		}

		pdb.data.waitSyncAhead()
		copied := copyQuiet(t, path)
		for _, file := range dataFiles(t, copied) {
			raw, err := os.ReadFile(file)
			require.NoError(t, err)
			safe := int(synced[filepath.Base(file)])
			require.LessOrEqual(t, safe, len(raw))
			raw = raw[:safe+rng.IntN(len(raw)-safe+1)]
			for j := safe; j < len(raw); j++ {
				raw[j] = byte(rng.Uint32())
			}
			require.NoError(t, os.WriteFile(file, raw, 0o600))
		}
		crashed := openData(t, copied, false, nil)
		got := readData(t, crashed)
		require.True(t, slices.ContainsFunc(states[flushed:],
			func(s map[string]string) bool {
				return maps.Equal(s, got)
			}), "after transaction %d", i)

		// It goes on from there.
		require.NoError(t, crashed.Update(func(tx database.Tx) error {
			b, err := tx.Metadata().CreateBucketIfNotExists(dataBucket)
			require.NoError(t, err)
			got["new"] = "value"

			return tx.(database.FileValues).PutInFile(
				b, []byte("new"), []byte("value"),
			)
		}))
		require.NoError(t, crashed.Close())
		crashed = openData(t, copied, false, nil)
		require.Equal(t, got, readData(t, crashed))
		require.NoError(t, crashed.Close())
	}
	require.Greater(t, deleted, 10)
}

// slowSync is a file whose syncs wait for a result.
type slowSync struct {
	filer
	started chan struct{}
	results chan error
}

func (f *slowSync) Sync() error {
	f.started <- struct{}{}

	return <-f.results
}

// TestSyncAhead checks that writes go on during a sync in the background, and that its
// failure is not lost.
func TestSyncAhead(t *testing.T) {
	pdb := openData(t, filepath.Join(t.TempDir(), "db"), true, nil)
	defer func() { require.NoError(t, pdb.Close()) }()
	store := pdb.data
	store.maxBlockFileSize = 1 << 20
	write := func(size int) {
		t.Helper()
		_, err := store.writeBlock(make([]byte, size))
		require.NoError(t, err)
	}
	write(1)
	real := store.writeCursor.curFile.file
	slow := &slowSync{real, make(chan struct{}, 9), make(chan error, 9)}
	store.writeCursor.curFile.file = slow
	defer func() { store.writeCursor.curFile.file = real }()

	// Only one runs at a time.
	write(2000)
	<-slow.started
	write(2000)
	write(2000)
	require.Empty(t, slow.started)

	// The sync in the foreground waits for it, and comes after it.
	failure := errors.New("failure")
	slow.results <- failure
	slow.results <- nil
	require.ErrorContains(t, store.syncBlocks(), "failure")
	require.Len(t, slow.started, 1)
	<-slow.started

	// It was reported, so the next one starts anew.
	slow.results <- nil
	require.NoError(t, store.syncBlocks())
	<-slow.started

	// A rollback waits before it truncates the file, and keeps the failure.
	num, offset := store.position()
	write(2000)
	<-slow.started
	slow.results <- failure
	slow.results <- nil
	store.handleRollback(num, offset)
	require.Nil(t, store.ahead)
	slow.results <- nil
	require.ErrorContains(t, store.syncBlocks(), "failure")
}
