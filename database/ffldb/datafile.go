// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"encoding/hex"
	"fmt"

	"github.com/btcsuite/btcd/database"
)

// Values of PutInFile are kept like blocks: a commit appends them to flat files and
// then puts their locations and the end of the files into the metadata. The files are
// synced before that metadata gets to the disk. So after a crash, each location that is
// there leads to its value, and what the files have after the end is cut off.
//
// The row of a value is empty until the commit, which fills in the location.

// Enforce transaction implements the database.FileValues interface.
var _ database.FileValues = (*transaction)(nil)

// dataKey is the key of a value, for messages.
type dataKey []byte

func (k dataKey) String() string { return hex.EncodeToString(k) }

// position returns where the next write goes.
func (s *blockStore) position() (fileNum, offset uint32) {
	wc := s.writeCursor
	wc.RLock()
	defer wc.RUnlock()

	return wc.curFileNum, wc.curOffset
}

// checkBucket returns the implementation of a bucket of this transaction.
func (tx *transaction) checkBucket(b database.Bucket) (*bucket, error) {
	if err := tx.checkClosed(); err != nil {
		return nil, err
	}
	own, ok := b.(*bucket)
	if !ok || own.tx != tx {
		str := "the bucket is not one of the transaction"
		return nil, makeDbErr(database.ErrDriverSpecific, str, nil)
	}

	return own, nil
}

// PutInFile stores a value in a flat file.
//
// This function is part of the database.FileValues interface implementation.
func (tx *transaction) PutInFile(b database.Bucket, key, value []byte) error {
	own, err := tx.checkBucket(b)
	if err != nil {
		return err
	}
	if err := own.Put(key, []byte{}); err != nil {
		return err
	}
	if tx.pendingData == nil {
		tx.pendingData = make(map[string][]byte)
	}
	full := string(bucketizedKey(own.id, key))
	if _, ok := tx.pendingData[full]; !ok {
		tx.pendingDataKeys = append(tx.pendingDataKeys, full)
	}
	tx.pendingData[full] = value

	return nil
}

// GetFromFile returns a value that PutInFile has stored.
//
// This function is part of the database.FileValues interface implementation.
func (tx *transaction) GetFromFile(b database.Bucket, key []byte) ([]byte, error) {
	own, err := tx.checkBucket(b)
	if err != nil {
		return nil, err
	}
	row := own.Get(key)
	if row == nil {
		return nil, nil
	}
	if len(row) == 0 {
		full := bucketizedKey(own.id, key)
		if value, ok := tx.pendingData[string(full)]; ok {
			return value, nil
		}
	}
	if len(row) != blockLocSize {
		str := fmt.Sprintf("the value of %v is not in a file", dataKey(key))
		return nil, makeDbErr(database.ErrCorruption, str, nil)
	}

	return tx.db.data.readBlock(dataKey(key), deserializeBlockLoc(row))
}

// PruneFiles marks the oldest files that are not needed any more for deletion.
//
// This function is part of the database.FileValues interface implementation.
func (tx *transaction) PruneFiles(buckets ...database.Bucket) error {
	if err := tx.checkClosed(); err != nil {
		return err
	}
	if !tx.writable {
		str := "prune files requires a writable database transaction"
		return makeDbErr(database.ErrTxNotWritable, str, nil)
	}
	store := tx.db.data
	first, _, _, err := scanFlatFiles(store.basePath, store.extension)
	if err != nil {
		return err
	}

	// The current file always stays.
	keep, _ := store.position()
	if first < 0 || uint32(first) >= keep {
		return nil
	}
	for _, b := range buckets {
		if _, err := tx.checkBucket(b); err != nil {
			return err
		}
		err := b.ForEach(func(_, row []byte) error {
			if len(row) == blockLocSize {
				keep = min(keep,
					deserializeBlockLoc(row).blockFileNum)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}
	tx.pendingDelData = nil
	for i := uint32(first); i < keep; i++ {
		tx.pendingDelData = append(tx.pendingDelData, i)
	}

	return nil
}

// writePendingData appends the values of the transaction to the files, and adds their
// locations and the new end to its metadata. The caller undoes the writes after an
// error.
func (tx *transaction) writePendingData() error {
	written := false
	for _, key := range tx.pendingDataKeys {
		// The row may have been deleted again, or replaced.
		row := tx.pendingKeys.Get([]byte(key))
		if row == nil || len(row) != 0 {
			continue
		}
		loc, err := tx.db.data.writeBlock(tx.pendingData[key])
		if err != nil {
			return err
		}
		err = tx.putKey([]byte(key), serializeBlockLoc(loc))
		if err != nil {
			return err
		}
		written = true
	}
	if !written {
		return nil
	}
	fileNum, offset := tx.db.data.position()

	return tx.metaBucket.Put(
		dataWriteLocKeyName, serializeWriteRow(fileNum, offset),
	)
}
