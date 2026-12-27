// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// MetadataReader reads the metadata of a database without a transaction, such as
// ffldb.Metadata does for a node that is stopped. A nil bucket is the top level.
type MetadataReader interface {
	// Get returns nil if there is no such key.
	Get(bucket, key []byte) ([]byte, error)

	// ForEach calls f from many goroutines, with values that are borrowed.
	ForEach(bucket []byte, workers int,
		f func(key, value []byte) error) error
}

// ErrCoinsUnfinished is returned for a UTXO set that belongs to no block, since
// the node was stopped while it was making or clearing the set.
var ErrCoinsUnfinished = errors.New("the UTXO set is unfinished")

// SavedBestBlock returns the best block of a stopped node.
func SavedBestBlock(meta MetadataReader) (int32, chainhash.Hash, error) {
	raw, err := meta.Get(nil, chainStateKeyName)
	if err != nil {
		return 0, chainhash.Hash{}, err
	}
	state, err := deserializeBestChainState(raw)

	return int32(state.height), state.hash, err
}

// SavedBlockHeight returns the height of a block in the best chain of a stopped
// node, and whether it is in there.
func SavedBlockHeight(meta MetadataReader, hash *chainhash.Hash) (int32, bool,
	error) {

	raw, err := meta.Get(hashIndexBucketName, hash[:])
	if err != nil || len(raw) != 4 {
		return 0, false, err
	}

	return int32(byteOrder.Uint32(raw)), true, nil
}

// SavedBlockHash returns the block at a height in the best chain of a stopped node.
func SavedBlockHash(meta MetadataReader, height int32) (chainhash.Hash, error) {
	var key [4]byte
	byteOrder.PutUint32(key[:], uint32(height))
	raw, err := meta.Get(heightIndexBucketName, key[:])
	if err != nil {
		return chainhash.Hash{}, err
	}
	if len(raw) != chainhash.HashSize {
		return chainhash.Hash{}, fmt.Errorf("the best chain has no block "+
			"at height %d", height)
	}

	return chainhash.Hash(raw), nil
}

// SavedCoinsTip returns the block that the UTXO set in the database of a stopped
// node belongs to. That may be an older one than its best block, whose coins the
// node still had in memory. It connects the blocks between them when it starts.
func SavedCoinsTip(meta MetadataReader) (int32, chainhash.Hash, error) {
	raw, err := meta.Get(nil, utxoStateConsistencyKeyName)
	switch {
	case err != nil:
		return 0, chainhash.Hash{}, err

	// A database from before there was a cache has the set of the best block.
	case raw == nil:
		return SavedBestBlock(meta)

	case string(raw) == utxoClearing:
		return 0, chainhash.Hash{}, ErrCoinsUnfinished

	case len(raw) != chainhash.HashSize:
		return 0, chainhash.Hash{}, errDeserialize(
			fmt.Sprintf("block of the UTXO set %x", raw))
	}
	hash := chainhash.Hash(raw)
	height, ok, err := SavedBlockHeight(meta, &hash)
	if err == nil && !ok {
		err = fmt.Errorf("the UTXO set belongs to block %v, which is not "+
			"in the best chain", hash)
	}

	return height, hash, err
}

// ForEachSavedCoin calls f for all coins in the database of a stopped node, from
// the given number of goroutines.
func ForEachSavedCoin(meta MetadataReader, workers int,
	f func(op *wire.OutPoint, entry *UtxoEntry) error) error {

	decode := withEntry(f)

	return meta.ForEach(utxoSetBucketName, workers,
		func(key, value []byte) error {
			op, err := decodeOutpointKey(key)
			if err != nil {
				return err
			}

			return decode(&op, value)
		})
}

// ForEachStoredCoin calls f for all coins of a coin store, from many goroutines.
func ForEachStoredCoin(snap *coinstore.Snapshot,
	f func(op *wire.OutPoint, entry *UtxoEntry) error) error {

	return snap.ForEach(withEntry(f))
}

// withEntry decodes the value of a coin for f.
func withEntry(f func(*wire.OutPoint, *UtxoEntry) error) func(*wire.OutPoint,
	[]byte) error {

	return func(op *wire.OutPoint, value []byte) error {
		entry, err := deserializeUtxoEntry(value)
		if err != nil {
			return fmt.Errorf("coin %v: %w", op, err)
		}

		return f(op, entry)
	}
}
