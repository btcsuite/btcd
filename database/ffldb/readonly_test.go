// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestMetadata reads two buckets and the top level of a closed database.
func TestMetadata(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	_, err := OpenMetadata(dir)
	require.ErrorContains(t, err, "no database")
	require.NoDirExists(t, dir)

	db, err := database.Create("ffldb", dir, wire.SimNet)
	require.NoError(t, err)
	block := btcutil.NewBlock(chaincfg.SimNetParams.GenesisBlock)
	want := make(map[string]string)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		require.NoError(t, tx.StoreBlock(block))
		meta := tx.Metadata()
		require.NoError(t, meta.Put([]byte("top"), []byte("level")))
		one, err := meta.CreateBucket([]byte("one"))
		require.NoError(t, err)
		two, err := meta.CreateBucket([]byte("two"))
		require.NoError(t, err)
		for i := range 3000 {
			key := []byte{byte(i), byte(i >> 8)}
			want[string(key)] = string(key[1:])
			require.NoError(t, one.Put(key, key[1:]))
			require.NoError(t, two.Put(key[:1], []byte("two")))
		}

		return nil
	}))
	require.NoError(t, db.Close())

	m, err := OpenMetadata(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, m.Close()) }()
	value, err := m.Get(nil, []byte("top"))
	require.NoError(t, err)
	require.Equal(t, "level", string(value))
	value, err = m.Get([]byte("two"), []byte{255})
	require.NoError(t, err)
	require.Equal(t, "two", string(value))
	value, err = m.Get([]byte("two"), []byte("none"))
	require.NoError(t, err)
	require.Nil(t, value)
	_, err = m.Get([]byte("three"), nil)
	require.ErrorContains(t, err, "no bucket")

	for _, workers := range []int{0, 1, 7, 1000} {
		var mu sync.Mutex
		got := make(map[string]string)
		require.NoError(t, m.ForEach([]byte("one"), workers,
			func(key, value []byte) error {
				mu.Lock()
				defer mu.Unlock()
				got[string(key)] = string(value)

				return nil
			}))
		require.Equal(t, want, got)
	}
	stop := errors.New("stop")
	require.ErrorIs(t, m.ForEach([]byte("one"), 3,
		func(key, _ []byte) error {
			if bytes.Equal(key, []byte{9, 9}) {
				return stop
			}
			return nil
		}), stop)

	raw, err := m.ReadBlock(block.Hash())
	require.NoError(t, err)
	stored, err := block.Bytes()
	require.NoError(t, err)
	require.Equal(t, stored, raw)
	_, err = m.ReadBlock(&chainhash.Hash{1})
	require.ErrorIs(t, err, ErrNoBlock)

	// Change one byte of the block.
	path := blockFilePath(dir, 0)
	file, err := os.ReadFile(path)
	require.NoError(t, err)
	file[20] ^= 1
	require.NoError(t, os.WriteFile(path, file, 0o600))
	_, err = m.ReadBlock(block.Hash())
	require.ErrorContains(t, err, "wrong checksum")
}
