// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2/gcs/builder"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// catchUpBatch is the number of blocks whose filters are stored in one
	// transaction.
	catchUpBatch = 128

	// catchUpLog is the time between two messages.
	catchUpLog = 10 * time.Second
)

// catchUpper is an index that can add many blocks of the main chain faster than one
// ConnectBlock after the other.
type catchUpper interface {
	Indexer

	// catchUp moves the index from its tip to a height.
	catchUp(chain blockScripts, height int32,
		interrupt <-chan struct{}) error
}

// blockScripts is the part of blockchain.BlockChain that catchUp needs.
type blockScripts interface {
	FetchBlockScripts(height int32) (*blockchain.BlockScripts, error)
}

// Ensure the CfIndex type implements the catchUpper interface.
var _ catchUpper = (*CfIndex)(nil)

// blockFilter is the serialized filter of a block, or the reason that there is none.
type blockFilter struct {
	hash, prev chainhash.Hash
	filter     []byte
	filterHash chainhash.Hash
	err        error
}

// makeBlockFilter returns the filter of the block at a height.
func makeBlockFilter(chain blockScripts, height int32) *blockFilter {
	s, err := chain.FetchBlockScripts(height)
	if err != nil {
		return &blockFilter{err: err}
	}
	f, err := builder.BuildBasicFilterFromScripts(
		&s.Hash, s.Outputs, s.Spent,
	)
	if err != nil {
		return &blockFilter{err: err}
	}
	filter, err := f.NBytes()

	return &blockFilter{
		hash: s.Hash, prev: s.PrevHash, filter: filter,
		filterHash: chainhash.DoubleHashH(filter), err: err,
	}
}

// catchUp builds the filters on all cores. They don't depend on each other. Only
// their headers do, so one goroutine computes these, and stores everything in the
// order of the chain. After a crash, the index goes on after the last transaction.
//
// This is part of the catchUpper interface.
func (idx *CfIndex) catchUp(chain blockScripts, height int32,
	interrupt <-chan struct{}) error {

	var (
		tip       *chainhash.Hash
		tipHeight int32
		header    chainhash.Hash
	)
	err := idx.db.View(func(dbTx database.Tx) error {
		var err error
		tip, tipHeight, err = dbFetchIndexerTip(dbTx, idx.Key())
		if err != nil || tipHeight < 0 {
			return err
		}
		raw, err := dbFetchFilterIdxEntry(
			dbTx, cfHeaderKeys[wire.GCSFilterRegular], tip,
		)
		if err != nil {
			return err
		}

		return header.SetBytes(raw)
	})
	if err != nil {
		return err
	}

	var (
		start   = time.Now()
		logged  = start
		first   = tipHeight + 1
		quit    = make(chan struct{})
		filters = makeBlockFilters(chain, first, height, quit)
		batch   = make([]*blockFilter, 0, idx.batch)
	)
	defer func() {
		// The caller may close the database afterwards, so wait for the
		// goroutines that read it.
		close(quit)
		for range filters {
		}
	}()
	for next := first; next <= height; {
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}

		batch = batch[:0]
		for range min(idx.batch, height-next+1) {
			batch = append(batch, <-<-filters)
		}
		err := idx.db.Update(func(dbTx database.Tx) error {
			return idx.connectFilters(dbTx, tip, &header, batch)
		})
		if err != nil {
			return err
		}
		tip = &batch[len(batch)-1].hash
		next += int32(len(batch))

		if now := time.Now(); now.Sub(logged) >= catchUpLog {
			logged = now
			log.Infof("Built the filters of %d blocks in %v (height "+
				"%d of %d)", next-first,
				now.Sub(start).Truncate(time.Second), next-1,
				height)
		}
	}

	return nil
}

// makeBlockFilters builds the filters of the blocks from first to last on all cores.
// The channel has one channel for each block, in order, which gets its filter. It is
// closed when nothing runs any more, after the last block or after quit is closed.
func makeBlockFilters(chain blockScripts, first, last int32,
	quit <-chan struct{}) <-chan chan *blockFilter {

	type job struct {
		height int32
		done   chan *blockFilter
	}
	var (
		jobs    = make(chan job)
		filters = make(chan chan *blockFilter, 2*catchUpBatch)
		wg      sync.WaitGroup
	)
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for j := range jobs {
				j.done <- makeBlockFilter(chain, j.height)
			}
		})
	}
	go func() {
		defer close(filters)
		defer wg.Wait()
		defer close(jobs)
		for height := first; height <= last; height++ {
			// There is room for the filter, so a worker never waits
			// for the reader.
			j := job{height, make(chan *blockFilter, 1)}
			select {
			case filters <- j.done:
			case <-quit:
				return
			}
			jobs <- j
		}
	}()

	return filters
}

// connectFilters stores the filters of the blocks after tip with their headers, and
// moves the index to the last. The header is the one of tip, and is moved too.
func (idx *CfIndex) connectFilters(dbTx database.Tx, tip,
	header *chainhash.Hash, filters []*blockFilter) error {

	stored, height, err := dbFetchIndexerTip(dbTx, idx.Key())
	if err != nil {
		return err
	}
	if !stored.IsEqual(tip) {
		return AssertError(fmt.Sprintf("the tip of the %s is %v, not %v",
			idx.Name(), stored, tip))
	}

	const kind = wire.GCSFilterRegular
	var both [2 * chainhash.HashSize]byte
	for _, f := range filters {
		if f.err != nil {
			return f.err
		}
		if !f.prev.IsEqual(tip) {
			return AssertError(fmt.Sprintf("block %v does not "+
				"extend %v, the tip of the %s", f.hash, tip,
				idx.Name()))
		}

		// See builder.MakeHeaderForFilter.
		copy(both[:], f.filterHash[:])
		copy(both[chainhash.HashSize:], header[:])
		next := chainhash.DoubleHashH(both[:])
		for _, entry := range []struct{ bucket, value []byte }{
			{cfIndexKeys[kind], f.filter},
			{cfHashKeys[kind], f.filterHash[:]},
			{cfHeaderKeys[kind], next[:]},
		} {
			err := dbStoreFilterIdxEntry(
				dbTx, entry.bucket, &f.hash, entry.value,
			)
			if err != nil {
				return err
			}
		}
		*header, tip = next, &f.hash
		height++
	}

	return dbPutIndexerTip(dbTx, idx.Key(), tip, height)
}
