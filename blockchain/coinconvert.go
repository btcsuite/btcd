// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
)

// convertBatch is the number of coins that VerifyCoins compares at once.
const convertBatch = 4096

// convertStep is how many coins ConvertCoins copies between two reports.
const convertStep = 1_000_000

// forEachCoin calls f for all coins of a database in the order of their keys. The
// value is only borrowed.
func forEachCoin(dbTx database.Tx,
	f func(op *wire.OutPoint, value []byte) error) error {

	bucket := dbTx.Metadata().Bucket(utxoSetBucketName)
	if bucket == nil {
		return errors.New("the database has no UTXO set of version 2")
	}

	return bucket.ForEach(func(key, value []byte) error {
		op, err := decodeOutpointKey(key)
		if err != nil {
			return err
		}

		return f(&op, value)
	})
}

// decodeOutpointKey is the inverse of outpointKey.
func decodeOutpointKey(key []byte) (wire.OutPoint, error) {
	var op wire.OutPoint
	if len(key) <= chainhash.HashSize {
		return op, errDeserialize(fmt.Sprintf("coin key %x", key))
	}
	copy(op.Hash[:], key)
	index, size := deserializeVLQ(key[chainhash.HashSize:])
	if chainhash.HashSize+size != len(key) || index > 1<<32-1 {
		return op, errDeserialize(fmt.Sprintf("coin key %x", key))
	}
	op.Index = uint32(index)

	return op, nil
}

// coinsTip returns the block that the UTXO set of a database belongs to. It may
// be older than the best block, if the node didn't stop cleanly.
func coinsTip(dbTx database.Tx) (int32, *chainhash.Hash, error) {
	raw := dbFetchUtxoStateConsistency(dbTx)
	if len(raw) != chainhash.HashSize {
		return 0, nil, fmt.Errorf("the UTXO set is not usable: %q", raw)
	}
	hash, err := chainhash.NewHash(raw)
	if err != nil {
		return 0, nil, err
	}
	height, err := dbFetchHeightByHash(dbTx, hash)

	return height, hash, err
}

// ConvertCoins copies the UTXO set of a database that no node is using into a new
// coinstore.Store. It needs no blocks, so it also works for pruned nodes. The
// database is only read. An interrupted conversion starts over. Progress is
// called from time to time, unless it is nil, and ends the conversion with an
// error.
//
// The store belongs to the same block as the UTXO set. A node goes on from there
// as it does after a crash: it connects the blocks that follow.
func ConvertCoins(db database.DB, dir string, progress func(coins int) error) error {
	return db.View(func(dbTx database.Tx) error {
		height, hash, err := coinsTip(dbTx)
		if err != nil {
			return err
		}
		l, err := coinstore.NewLoader(dir)
		if err != nil {
			return err
		}
		defer l.Abort()
		n := 0
		err = forEachCoin(dbTx, func(op *wire.OutPoint, v []byte) error {
			if n++; n%convertStep == 0 && progress != nil {
				if err := progress(n); err != nil {
					return err
				}
			}

			return l.Add(op, v)
		})
		if err != nil {
			return err
		}

		return l.Finish(height, *hash)
	})
}

// VerifyCoins checks that a store has the same coins as a database, and belongs
// to the same block. It returns the number of coins.
func VerifyCoins(db database.DB, store *coinstore.Store) (int, error) {
	n := 0
	err := db.View(func(dbTx database.Tx) error {
		height, hash, err := coinsTip(dbTx)
		if err != nil {
			return err
		}
		if h, got := store.Tip(); h != height || got != *hash {
			return fmt.Errorf("the store is at block %v, and the "+
				"database at %v", got, hash)
		}
		snap, err := store.Snapshot()
		if err != nil {
			return err
		}
		defer snap.Release()

		var (
			ops    []wire.OutPoint
			values [][]byte
			coins  = make([]coinstore.Coin, convertBatch)
		)
		compare := func() error {
			if err := snap.Fetch(ops, coins); err != nil {
				return err
			}
			for i := range ops {
				if !coins[i].Found ||
					!bytes.Equal(coins[i].Value, values[i]) {

					return fmt.Errorf("coin %v differs",
						ops[i])
				}
			}
			n += len(ops)
			ops, values = ops[:0], values[:0]

			return nil
		}
		err = forEachCoin(dbTx, func(op *wire.OutPoint, v []byte) error {
			ops = append(ops, *op)
			values = append(values, bytes.Clone(v))
			if len(ops) < convertBatch {
				return nil
			}

			return compare()
		})
		if err != nil {
			return err
		}

		return compare()
	})
	if err != nil {
		return 0, err
	}

	// All coins of the database are in the store, so equal numbers mean that
	// it has no others.
	if st := store.Stats(); st.Blocks == 0 && st.Coins != uint64(n) {
		return 0, fmt.Errorf("the store has %d coins, and the database "+
			"%d", st.Coins, n)
	}

	return n, nil
}
