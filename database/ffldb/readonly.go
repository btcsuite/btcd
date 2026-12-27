// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// metadataParts is the number of key ranges that ForEach reads at once at most.
// Each has the keys that start with one byte.
const metadataParts = 256

// Metadata reads the metadata of a database that no one is using. Opening a
// database in the usual way may repair it, compact it, or cut off the end of a
// block file. This never writes anything. So it shows what was on disk when the
// database was closed, or after a crash.
type Metadata struct {
	ldb *leveldb.DB
	dir string
}

// OpenMetadata opens the metadata of the database in a directory. It fails if
// the database is in use, and keeps others from opening it until Close.
func OpenMetadata(dbPath string) (*Metadata, error) {
	dir := filepath.Join(dbPath, metadataDbName)

	// Without a lock file, leveldb would make one.
	for _, name := range []string{"CURRENT", "LOCK"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return nil, fmt.Errorf("no database in %s: %w", dbPath, err)
		}
	}
	options := ldbOptions(false)
	options.ReadOnly = true
	options.ErrorIfMissing = true
	ldb, err := leveldb.OpenFile(dir, options)
	if err != nil {
		return nil, fmt.Errorf("unable to read %s, which must not be in "+
			"use: %w", dbPath, err)
	}

	return &Metadata{ldb, dbPath}, nil
}

// Close ends the use of the database.
func (m *Metadata) Close() error { return m.ldb.Close() }

// get returns the value of a leveldb key, or nil if there is none.
func (m *Metadata) get(key []byte) ([]byte, error) {
	value, err := m.ldb.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}

	return value, err
}

// bucketID returns the ID of a bucket at the top level, which has no name itself.
func (m *Metadata) bucketID(name []byte) ([4]byte, error) {
	if name == nil {
		return metadataBucketID, nil
	}
	raw, err := m.get(bucketIndexKey(metadataBucketID, name))
	if err != nil {
		return [4]byte{}, err
	}
	if len(raw) != 4 {
		return [4]byte{}, fmt.Errorf("the database has no bucket %q", name)
	}

	return [4]byte(raw), nil
}

// Get returns a value of a bucket, or nil if it has no such key. A nil bucket is
// the top level.
func (m *Metadata) Get(bucket, key []byte) ([]byte, error) {
	id, err := m.bucketID(bucket)
	if err != nil {
		return nil, err
	}

	return m.get(bucketizedKey(id, key))
}

// ForEach calls f for every key of a bucket at the top level, in no particular
// order and from the given number of goroutines. The key and the value are only
// borrowed. It ends early if f returns an error.
func (m *Metadata) ForEach(bucket []byte, workers int,
	f func(key, value []byte) error) error {

	id, err := m.bucketID(bucket)
	if err != nil {
		return err
	}
	var (
		wg   sync.WaitGroup
		next atomic.Int32
		stop atomic.Bool
		errs [metadataParts]error
	)
	for range min(max(workers, 1), metadataParts) {
		wg.Go(func() {
			for !stop.Load() {
				i := int(next.Add(1)) - 1
				if i >= metadataParts {
					return
				}
				errs[i] = m.forEachIn(id, byte(i), &stop, f)
				if errs[i] != nil {
					stop.Store(true)
				}
			}
		})
	}
	wg.Wait()

	return errors.Join(errs[:]...)
}

// forEachIn calls f for the keys of a bucket that start with a byte.
func (m *Metadata) forEachIn(id [4]byte, first byte, stop *atomic.Bool,
	f func(key, value []byte) error) error {

	iter := m.ldb.NewIterator(
		util.BytesPrefix(bucketizedKey(id, []byte{first})),
		&opt.ReadOptions{DontFillCache: true},
	)
	defer iter.Release()
	for iter.Next() && !stop.Load() {
		if err := f(iter.Key()[len(id):], iter.Value()); err != nil {
			return err
		}
	}

	return iter.Error()
}

// ErrNoBlock is returned for a block that the database doesn't have. It may have
// been pruned.
var ErrNoBlock = errors.New("the database doesn't have the block")

// ReadBlock returns a serialized block, whose checksum was right.
func (m *Metadata) ReadBlock(hash *chainhash.Hash) ([]byte, error) {
	raw, err := m.get(bucketizedKey(blockIdxBucketID, hash[:]))
	if err != nil {
		return nil, err
	}
	if len(raw) < blockLocSize {
		return nil, fmt.Errorf("block %v: %w", hash, ErrNoBlock)
	}
	loc := deserializeBlockLoc(raw)
	file, err := os.Open(blockFilePath(m.dir, loc.blockFileNum))
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	// The block comes after the network and its length, and before a checksum
	// of all that.
	const before, after = 8, 4
	if loc.blockLen < before+after {
		return nil, fmt.Errorf("block %v has %d bytes", hash, loc.blockLen)
	}
	record := make([]byte, loc.blockLen)
	if _, err := file.ReadAt(record, int64(loc.fileOffset)); err != nil {
		return nil, fmt.Errorf("block %v: %w", hash, err)
	}
	end := len(record) - after
	if crc32.Checksum(record[:end], castagnoli) !=
		binary.BigEndian.Uint32(record[end:]) {

		return nil, fmt.Errorf("block %v has a wrong checksum", hash)
	}

	return record[before:end], nil
}
