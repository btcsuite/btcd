// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinbench

import (
	"errors"
	"iter"
	"path/filepath"
	"slices"

	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb" // The driver.
	"github.com/btcsuite/btcd/wire/v2"
)

var (
	coinBucket    = []byte("utxosetv2")
	journalBucket = []byte("spendjournal")
)

// ffldbStore keeps coins and journals in the database of btcd, in the way that
// the blockchain package does.
type ffldbStore struct{ db database.DB }

// OpenFFLDB opens btcd's database as a store.
func OpenFFLDB(dir string) (Store, error) {
	path := filepath.Join(dir, "blocks_ffldb")
	db, err := database.Open("ffldb", path, wire.MainNet)
	var dbErr database.Error
	if errors.As(err, &dbErr) &&
		dbErr.ErrorCode == database.ErrDbDoesNotExist {

		db, err = database.Create("ffldb", path, wire.MainNet)
	}
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx database.Tx) error {
		for _, name := range [][]byte{coinBucket, journalBucket} {
			_, err := tx.Metadata().CreateBucketIfNotExists(name)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	return &ffldbStore{db}, nil
}

// Load loads coins in the same batches as the handoff of a fast sync.
func (s *ffldbStore) Load(rows iter.Seq2[[]byte, []byte]) error {
	return s.db.(database.BulkLoader).BulkLoad([][]byte{coinBucket}, rows)
}

func (s *ffldbStore) Get(key []byte) ([]byte, error) {
	var value []byte
	err := s.db.View(func(tx database.Tx) error {
		value = slices.Clone(tx.Metadata().Bucket(coinBucket).Get(key))
		return nil
	})

	return value, err
}

func (s *ffldbStore) PutSpent(hash [32]byte, journal []byte) error {
	return s.db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(journalBucket).Put(hash[:], journal)
	})
}

// Flush writes the coins and then what the database caches. btcd leaves the
// latter to the database, which does it every five minutes or 100 MB.
func (s *ffldbStore) Flush(puts []Row, deletes [][]byte) error {
	err := s.db.Update(func(tx database.Tx) error {
		coins := tx.Metadata().Bucket(coinBucket)
		for _, key := range deletes {
			if err := coins.Delete(key); err != nil {
				return err
			}
		}
		for _, row := range puts {
			if err := coins.Put(row.Key, row.Value); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	return s.db.(database.Flusher).Flush()
}

func (s *ffldbStore) Close() error { return s.db.Close() }
