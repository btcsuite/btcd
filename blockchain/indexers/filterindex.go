// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/filterstore"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
)

// FilterIndex keeps the compact filters in a filterstore.Store instead of the
// database of the blocks. A CfIndex can look them up in it.
//
// Like StoreIndex, it takes the place of a Manager, and passes everything on to
// another one that has the rest of the indexes. The store is not part of the database
// transactions. Init compares it with the chain, so the order in which the two get to
// the disk doesn't matter. A filter index in the database is only read.
type FilterIndex struct {
	db     database.DB
	params *chaincfg.Params
	dir    string
	next   blockchain.IndexManager

	// mu guards the fields below.
	mu    sync.RWMutex
	store *filterstore.Store
	chain *blockchain.BlockChain
}

var (
	_ blockchain.IndexManager  = (*FilterIndex)(nil)
	_ blockchain.HandoffIndex  = (*FilterIndex)(nil)
	_ blockchain.HandoffSyncer = (*FilterIndex)(nil)
)

// NewFilterIndex returns an index in a directory. It is opened by Init or by
// PrepareHandoff, and must be closed. Next may be nil.
func NewFilterIndex(dir string, db database.DB, params *chaincfg.Params,
	next blockchain.IndexManager) *FilterIndex {

	return &FilterIndex{db: db, params: params, dir: dir, next: next}
}

// open opens the store, unless it is open already.
func (idx *FilterIndex) open() (*filterstore.Store, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.store != nil {
		return idx.store, nil
	}
	store, err := filterstore.Open(idx.dir)
	if err != nil {
		return nil, fmt.Errorf("unable to open the filter store in %s: "+
			"%w", idx.dir, err)
	}
	idx.store = store

	return store, nil
}

// Close closes the store.
func (idx *FilterIndex) Close() error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.store == nil {
		return nil
	}
	err := idx.store.Close()
	idx.store = nil

	return err
}

// current returns the open store.
func (idx *FilterIndex) current() (*filterstore.Store, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.store == nil {
		return nil, errNoStore
	}

	return idx.store, nil
}

// Init opens the store, moves its end to the last filter that fits the main chain,
// and adds those that are missing.
//
// This is part of the blockchain.IndexManager interface.
func (idx *FilterIndex) Init(chain *blockchain.BlockChain,
	interrupt <-chan struct{}) error {

	if idx.next != nil {
		if err := idx.next.Init(chain, interrupt); err != nil {
			return err
		}
	}
	store, err := idx.open()
	if err != nil {
		return err
	}
	idx.mu.Lock()
	idx.chain = chain
	idx.mu.Unlock()

	best := chain.BestSnapshot().Height
	hashes := func(height int32) (chainhash.Hash, bool) {
		if height > best {
			return chainhash.Hash{}, false
		}
		hash, err := chain.BlockHashByHeight(height)
		if err != nil {
			return chainhash.Hash{}, false
		}

		return *hash, true
	}
	end, err := store.Settle(hashes)
	if err != nil || end == best+1 {
		return err
	}

	log.Infof("Catching up the filter store from height %d to %d", end-1,
		best)
	if err := idx.addAll(store, chain, end, best, interrupt); err != nil {
		return err
	}
	end, err = store.Settle(hashes)
	if err != nil {
		return err
	}
	if end != best+1 {
		return AssertError(fmt.Sprintf("the filter store ends before "+
			"height %d, not after %d", end, best))
	}
	log.Infof("The filter store has caught up to height %d", best)

	return store.Sync()
}

// addAll adds the filters from the height first to last that are missing, on all
// cores. What was added stays if it is interrupted.
func (idx *FilterIndex) addAll(store *filterstore.Store,
	chain *blockchain.BlockChain, first, last int32,
	interrupt <-chan struct{}) error {

	var (
		next, done atomic.Int32
		wg         sync.WaitGroup
		errs       = make(chan error, 1)
		start      = time.Now()
		finished   = make(chan struct{})
	)
	next.Store(first)
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for len(errs) == 0 {
				height := next.Add(1) - 1
				if height > last {
					return
				}
				err := errInterruptRequested
				if !interruptRequested(interrupt) {
					err = idx.add(store, chain, height)
				}
				if err != nil {
					select {
					case errs <- err:
					default:
					}
					return
				}
				done.Add(1)
			}
		})
	}
	go func() {
		wg.Wait()
		close(finished)
	}()

	ticker := time.NewTicker(catchUpLog)
	defer ticker.Stop()
	for {
		select {
		case <-finished:
			select {
			case err := <-errs:
				return err
			default:
				return nil
			}

		case <-ticker.C:
			log.Infof("Added %d of %d filters in %v", done.Load(),
				last-first+1,
				time.Since(start).Truncate(time.Second))
		}
	}
}

// add adds the filter at a height, unless the store has it. It comes from the index
// in the database, if there is one, or is built.
func (idx *FilterIndex) add(store *filterstore.Store,
	chain *blockchain.BlockChain, height int32) error {

	hash, err := chain.BlockHashByHeight(height)
	if err != nil {
		return err
	}
	if has, err := store.Has(height, hash); err != nil || has {
		return err
	}
	filter, err := idx.fromDatabase(hash)
	if err != nil {
		return err
	}
	if filter == nil {
		f := makeBlockFilter(chain, height)
		if f.err != nil {
			return f.err
		}
		filter = f.filter
	}

	return store.Put(height, hash, filter)
}

// fromDatabase returns the filter of a block from the index in the database, or nil if
// that doesn't have it, or not with the right hash. A drop of that index may have been
// interrupted, so that only some of its buckets are left.
func (idx *FilterIndex) fromDatabase(block *chainhash.Hash) ([]byte, error) {
	const kind = wire.GCSFilterRegular
	var filter, hash []byte
	err := idx.db.View(func(dbTx database.Tx) error {
		parent := dbTx.Metadata().Bucket(cfIndexParentBucketKey)
		if parent == nil || parent.Bucket(cfIndexKeys[kind]) == nil ||
			parent.Bucket(cfHashKeys[kind]) == nil {

			return nil
		}
		var err error
		filter, err = dbFetchFilterIdxEntry(dbTx, cfIndexKeys[kind], block)
		if err != nil {
			return err
		}
		hash, err = dbFetchFilterIdxEntry(dbTx, cfHashKeys[kind], block)

		// The memory belongs to the transaction.
		filter = append([]byte(nil), filter...)
		hash = append([]byte(nil), hash...)

		return err
	})
	if err != nil || len(filter) == 0 {
		return nil, err
	}
	if string(chainhash.DoubleHashB(filter)) != string(hash) {
		return nil, nil
	}

	return filter, nil
}

// serializedFilter returns the filter of a block as it is stored and sent.
func serializedFilter(block *btcutil.Block, spent []blockchain.SpentTxOut) (
	[]byte, error) {

	f, err := buildFilter(block, spent)
	if err != nil {
		return nil, err
	}

	return f.NBytes()
}

// ConnectBlock adds a block at the end of the main chain.
//
// This is part of the blockchain.IndexManager interface.
func (idx *FilterIndex) ConnectBlock(dbTx database.Tx, block *btcutil.Block,
	spent []blockchain.SpentTxOut) error {

	if idx.next != nil {
		err := idx.next.ConnectBlock(dbTx, block, spent)
		if err != nil {
			return err
		}
	}
	store, err := idx.current()
	if err != nil {
		return err
	}

	// If a transaction of the database fails, the store still has the block.
	height, prev := block.Height(), &block.MsgBlock().Header.PrevBlock
	if err := store.Truncate(height); err != nil {
		return err
	}
	if height > 0 {
		e, err := store.Entry(height-1, prev)
		if err != nil {
			return err
		}
		if e == nil {
			return AssertError(fmt.Sprintf("the filter store "+
				"doesn't have the block before %v",
				block.Hash()))
		}
	}
	filter, err := serializedFilter(block, spent)
	if err != nil {
		return err
	}

	return store.Connect(block.Hash(), filter)
}

// DisconnectBlock removes the last block of the main chain.
//
// This is part of the blockchain.IndexManager interface.
func (idx *FilterIndex) DisconnectBlock(dbTx database.Tx, block *btcutil.Block,
	spent []blockchain.SpentTxOut) error {

	if idx.next != nil {
		err := idx.next.DisconnectBlock(dbTx, block, spent)
		if err != nil {
			return err
		}
	}
	store, err := idx.current()
	if err != nil {
		return err
	}

	return store.Truncate(block.Height())
}

// PrepareHandoff opens the store, and adds the genesis block.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *FilterIndex) PrepareHandoff(database.Tx) error {
	store, err := idx.open()
	if err != nil {
		return err
	}
	if err := store.Truncate(0); err != nil {
		return err
	}
	genesis := btcutil.NewBlock(idx.params.GenesisBlock)
	filter, err := serializedFilter(genesis, nil)
	if err != nil {
		return err
	}

	return store.Put(0, genesis.Hash(), filter)
}

// HandoffBlock adds a block. There is nothing left to store in the database.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *FilterIndex) HandoffBlock(block *btcutil.Block,
	spent []blockchain.SpentTxOut) (func(database.Tx) error, int, error) {

	store, err := idx.current()
	if err != nil {
		return nil, 0, err
	}
	filter, err := serializedFilter(block, spent)
	if err != nil {
		return nil, 0, err
	}
	err = store.Put(block.Height(), block.Hash(), filter)

	return func(database.Tx) error { return nil }, 0, err
}

// SyncHandoff makes everything durable that HandoffBlock has added.
//
// This is part of the blockchain.HandoffSyncer interface.
func (idx *FilterIndex) SyncHandoff() error {
	store, err := idx.current()
	if err != nil {
		return err
	}

	return store.Sync()
}

// HasHandoffBlock returns whether a block was added. The index can't be used
// together with pruning, so nobody asks.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *FilterIndex) HasHandoffBlock(database.Tx, *chainhash.Hash) bool {
	return false
}

// FinishHandoff computes the filter headers, makes the store durable and closes it.
// Init opens it again, and adds what is missing.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *FilterIndex) FinishHandoff(_ database.Tx, blocks []chainhash.Hash) (
	int32, error) {

	store, err := idx.current()
	if err != nil {
		return 0, err
	}
	end, err := store.Settle(func(height int32) (chainhash.Hash, bool) {
		if int(height) >= len(blocks) {
			return chainhash.Hash{}, false
		}

		return blocks[height], true
	})
	if err != nil {
		return 0, err
	}
	log.Infof("Built the filters of %d blocks during the sync, %d MB", end,
		store.Size()>>20)

	return end - 1, idx.Close()
}

// lookup returns a part of what is stored for each block, and nil for those that aren't
// in the main chain.
func (idx *FilterIndex) lookup(part cfPart, blocks []*chainhash.Hash) ([][]byte,
	error) {

	idx.mu.RLock()
	store, chain := idx.store, idx.chain
	idx.mu.RUnlock()
	if store == nil || chain == nil {
		return nil, errNoStore
	}
	named := make([]filterstore.Block, len(blocks))
	for i, block := range blocks {
		// No block of the store has the height -1.
		height, err := chain.BlockHeightByHash(block)
		if err != nil {
			height = -1
		}
		named[i] = filterstore.Block{Height: height, Hash: *block}
	}
	if part == cfFilter {
		return store.Filters(named)
	}

	entries := make([][]byte, len(blocks))
	for i := range named {
		e, err := store.Entry(named[i].Height, &named[i].Hash)
		switch {
		case err != nil:
			return nil, err
		case e == nil:
		case part == cfHeader:
			entries[i] = e.Header[:]
		default:
			entries[i] = e.FilterHash[:]
		}
	}

	return entries, nil
}

// NewStoreCfIndex returns a filter index that looks filters up in a store.
func NewStoreCfIndex(idx *FilterIndex) *CfIndex {
	c := NewCfIndex(idx.db, idx.params)
	c.store = idx

	return c
}

// DropFilterIndex deletes the store in a directory, if there is one.
func DropFilterIndex(dir string) error {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	log.Infof("Deleting the filter store in %s", dir)

	return filterstore.Remove(dir)
}
