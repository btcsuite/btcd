// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
)

// spendFilesBucketName is the name of the bucket for spend journal entries that are
// kept in flat files. It has the same keys as the spend journal bucket, and the same
// values, but only the database knows where they are.
//
// An entry may be in either bucket, or in both if the block was connected again after
// Config.SpendFiles was changed. That option only says where new entries go. Both have
// the same value then, because the block and the chain below it determine it. Entries
// without outputs are always in the spend journal bucket.
var spendFilesBucketName = []byte("spendjournalfiles")

// spendFilesKeyName is set in a database that was made with
// Config.SpendFilesForNew, so that it keeps new entries in files without any option.
var spendFilesKeyName = []byte("spendfilesdefault")

// dbPutSpendFilesDefault records in a new database that it keeps the spend journal
// in files, if the database can do that.
func dbPutSpendFilesDefault(dbTx database.Tx) error {
	if _, ok := dbTx.(database.FileValues); !ok {
		return nil
	}

	return dbTx.Metadata().Put(spendFilesKeyName, []byte{1})
}

// useSpendFiles returns whether new entries of the spend journal go to files.
func (b *BlockChain) useSpendFiles(config *Config) (bool, error) {
	if config.NoSpendFiles {
		return false, nil
	}
	if config.SpendFiles {
		return true, nil
	}
	var recorded bool
	err := b.db.View(func(dbTx database.Tx) error {
		recorded = dbTx.Metadata().Get(spendFilesKeyName) != nil
		return nil
	})

	return recorded, err
}

// openSpendFiles prepares the database for spend journal entries in files.
func (b *BlockChain) openSpendFiles() error {
	return b.db.Update(func(dbTx database.Tx) error {
		if _, ok := dbTx.(database.FileValues); !ok {
			return errors.New("the database can't keep the spend " +
				"journal in files")
		}
		_, err := dbTx.Metadata().CreateBucketIfNotExists(
			spendFilesBucketName,
		)

		return err
	})
}

// dbPutSerializedSpent stores a serialized spend journal entry, in a file if files is
// set.
func dbPutSerializedSpent(dbTx database.Tx, blockHash *chainhash.Hash,
	serialized []byte, files bool) error {

	meta := dbTx.Metadata()
	if !files || len(serialized) == 0 {
		return meta.Bucket(spendJournalBucketName).Put(
			blockHash[:], serialized,
		)
	}

	return dbTx.(database.FileValues).PutInFile(
		meta.Bucket(spendFilesBucketName), blockHash[:], serialized,
	)
}

// dbFetchSerializedSpent returns the serialized spend journal entry of a block, or nil
// if there is none. It is only valid during the transaction.
func dbFetchSerializedSpent(dbTx database.Tx, blockHash *chainhash.Hash) ([]byte,
	error) {

	meta := dbTx.Metadata()
	serialized := meta.Bucket(spendJournalBucketName).Get(blockHash[:])
	if len(serialized) > 0 {
		return serialized, nil
	}
	bucket := meta.Bucket(spendFilesBucketName)
	if bucket == nil {
		return serialized, nil
	}
	value, err := dbTx.(database.FileValues).GetFromFile(bucket, blockHash[:])
	if err != nil || value != nil {
		return value, err
	}

	return serialized, nil
}

// dbDeleteSpent deletes the spend journal entry of a block from wherever it is.
func dbDeleteSpent(dbTx database.Tx, blockHash *chainhash.Hash) error {
	meta := dbTx.Metadata()
	if bucket := meta.Bucket(spendFilesBucketName); bucket != nil {
		if err := bucket.Delete(blockHash[:]); err != nil {
			return err
		}
	}

	return meta.Bucket(spendJournalBucketName).Delete(blockHash[:])
}

// dbPruneSpendFiles deletes the files that only have entries which were deleted.
func dbPruneSpendFiles(dbTx database.Tx) error {
	bucket := dbTx.Metadata().Bucket(spendFilesBucketName)
	if bucket == nil {
		return nil
	}

	return dbTx.(database.FileValues).PruneFiles(bucket)
}
