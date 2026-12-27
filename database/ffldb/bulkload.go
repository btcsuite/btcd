// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"iter"
	"sync"

	"github.com/btcsuite/btcd/database"
	"github.com/syndtr/goleveldb/leveldb"
)

// bulkLoadBatch is the number of bytes of rows that BulkLoad commits at once. It has
// two batches in memory.
// Flushes of the cache have to wait that long for each other.
const bulkLoadBatch = 64 << 20

// Enforce db implements the database.BulkLoader and database.Flusher interfaces.
var (
	_ database.BulkLoader = (*db)(nil)
	_ database.Flusher    = (*db)(nil)
)

// Flush writes the cache to disk.
//
// This function is part of the database.Flusher interface implementation.
func (db *db) Flush() error {
	db.writeLock.Lock()
	defer db.writeLock.Unlock()
	db.closeLock.RLock()
	defer db.closeLock.RUnlock()
	if db.closed {
		return makeDbErr(database.ErrDbNotOpen, errDbNotOpenStr, nil)
	}

	return db.cache.flush()
}

// BulkLoad stores sorted rows in a bucket without the cache. They go into sorted
// tables right away, which leveldb only has to move to their level later, since
// they don't overlap.
//
// This function is part of the database.BulkLoader interface implementation.
func (db *db) BulkLoad(path [][]byte, rows iter.Seq2[[]byte, []byte]) error {
	// The transaction keeps the database open. The write lock has to come
	// first, as in all writers, or Close could wait for this and this for a
	// writer that waits for Close.
	db.writeLock.Lock()
	tx, err := db.begin(false)
	if err != nil {
		db.writeLock.Unlock()
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Earlier transactions must not be younger than the rows after a crash.
	err = db.cache.flush()
	db.writeLock.Unlock()
	if err != nil {
		return err
	}

	b := database.Bucket(tx.metaBucket)
	for _, name := range path {
		if b = b.Bucket(name); b == nil {
			str := fmt.Sprintf("bucket %q does not exist", name)
			return makeDbErr(database.ErrBucketNotFound, str, nil)
		}
	}
	id := b.(*bucket).id

	// Write each batch while the next one is collected.
	var (
		wg       sync.WaitGroup
		writeErr error
		full     = make(chan *rowBatch)
		empty    = make(chan *rowBatch, 2)
		failed   = make(chan struct{})
	)
	wg.Go(func() {
		for batch := range full {
			if writeErr = db.writeBatch(batch); writeErr != nil {
				close(failed)
				return
			}
			batch.reset()
			empty <- batch
		}
	})
	for range cap(empty) {
		batch := rowBatches.Get().(*rowBatch)
		defer func() {
			batch.reset()
			rowBatches.Put(batch)
		}()
		empty <- batch
	}

	err = collectRows(id, rows, full, empty, failed)
	wg.Wait()

	return cmp.Or(writeErr, err)
}

// collectRows sends the rows in batches to full, which it closes at the end. It takes
// the memory for them from empty, and stops early when failed is closed. If the rows
// are not in order, it returns an error, and the last batch is not sent.
func collectRows(id [4]byte, rows iter.Seq2[[]byte, []byte], full chan<- *rowBatch,
	empty <-chan *rowBatch, failed <-chan struct{}) error {

	defer close(full)
	batch := <-empty
	send := func() bool {
		select {
		case full <- batch:
		case <-failed:
			return false
		}
		select {
		case batch = <-empty:
			return true
		case <-failed:
			return false
		}
	}
	var last []byte
	for key, value := range rows {
		if last != nil && bytes.Compare(key, last) <= 0 {
			return errors.New("the rows are not sorted")
		}
		last = append(last[:0], key...)
		batch.add(id, key, value)
		if len(batch.data) >= bulkLoadBatch && !send() {
			return nil
		}
	}
	if len(batch.rows) > 0 {
		send()
	}

	return nil
}

// rowBatch has sorted rows for leveldb. They are copies, so that the memory of the
// caller can change.
type rowBatch struct {
	data []byte
	rows []batchRow
}

// batchRow is where in the data the value of a row starts and ends. Its key comes
// right before that, after the value of the row before.
type batchRow struct{ value, end int }

// rowBatches keeps the memory of batches for the next load.
var rowBatches = sync.Pool{New: func() any { return new(rowBatch) }}

func (b *rowBatch) reset() { b.data, b.rows = b.data[:0], b.rows[:0] }

// add appends a row of a bucket.
func (b *rowBatch) add(id [4]byte, key, value []byte) {
	b.data = append(b.data, id[:]...)
	b.data = append(b.data, key...)
	start := len(b.data)
	b.data = append(b.data, value...)
	b.rows = append(b.rows, batchRow{start, len(b.data)})
}

// writeBatch commits a batch. It goes from the last row to the first. The skip list
// that leveldb collects them in then finds the place of a row, which is the start,
// with one comparison per level instead of several. As the transaction ends with the
// batch, no table has rows from two of them, and so the tables still don't overlap.
func (db *db) writeBatch(b *rowBatch) error {
	return db.cache.updateDB(func(ldbTx *leveldb.Transaction) error {
		for i := len(b.rows) - 1; i >= 0; i-- {
			start := 0
			if i > 0 {
				start = b.rows[i-1].end
			}
			key := b.data[start:b.rows[i].value]
			value := b.data[b.rows[i].value:b.rows[i].end]
			if err := ldbTx.Put(key, value, nil); err != nil {
				str := fmt.Sprintf("failed to load key %q", key)
				return convertErr(str, err)
			}
		}

		return nil
	})
}
