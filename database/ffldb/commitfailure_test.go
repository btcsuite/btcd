// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

// brokenStorage can't sync the manifest while it is broken.
type brokenStorage struct {
	storage.Storage
	broken bool
}

func (s *brokenStorage) Create(fd storage.FileDesc) (storage.Writer, error) {
	w, err := s.Storage.Create(fd)
	if err == nil && fd.Type == storage.TypeManifest {
		return &brokenWriter{w, s}, nil
	}

	return w, err
}

type brokenWriter struct {
	storage.Writer
	s *brokenStorage
}

func (w *brokenWriter) Sync() error {
	if w.s.broken {
		return errors.New("sync failed")
	}

	return w.Writer.Sync()
}

// TestCommitFailure checks that the process ends if leveldb can't commit, and
// that the database opens again then. The transaction may be in the manifest
// although its commit failed.
func TestCommitFailure(t *testing.T) {
	path := t.TempDir()
	files, err := storage.OpenFile(path, false)
	require.NoError(t, err)
	defer func() { _ = files.Close() }()
	disk := &brokenStorage{Storage: files}
	ldb, err := leveldb.Open(disk, nil)
	require.NoError(t, err)
	cache := newDbCache(ldb, nil, nil, defaultCacheSize, defaultFlushSecs)
	put := func(key string) error {
		return cache.updateDB(func(tx *leveldb.Transaction) error {
			return tx.Put([]byte(key), []byte("value"), nil)
		})
	}
	require.NoError(t, put("first"))

	code := 0
	exit = func(c int) { code = c }
	defer func() { exit = os.Exit }()
	disk.broken = true
	require.ErrorContains(t, put("second"), "sync failed")
	require.Equal(t, 1, code)

	copied := filepath.Join(t.TempDir(), "copy")
	require.NoError(t, os.CopyFS(copied, os.DirFS(path)))
	ldb, err = leveldb.OpenFile(copied, nil)
	require.NoError(t, err)
	value, err := ldb.Get([]byte("first"), nil)
	require.NoError(t, err)
	require.Equal(t, "value", string(value))
	require.NoError(t, ldb.Close())
}
