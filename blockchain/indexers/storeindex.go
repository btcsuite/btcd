// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexstore"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
)

// bulkBlocks is the number of missing blocks from which on the store is told to
// expect many.
const bulkBlocks = 10_000

// errNoStore is returned when the store isn't open, which is a bug.
var errNoStore = errors.New("the index store isn't open")

// StoreIndex keeps the transaction index, and the address index if that is wanted,
// in an indexstore.Store instead of the database of the blocks. TxIndex and
// AddrIndex can look things up in it.
//
// It takes the place of a Manager, and passes everything on to another one that has
// the rest of the indexes. The store is not part of the database transactions. It
// may be behind the chain after a crash, or have blocks that the chain has lost.
// Init finds out by comparing the hashes, so the order in which the two get to the
// disk doesn't matter.
type StoreIndex struct {
	db     database.DB
	params *chaincfg.Params
	dir    string
	addrs  bool
	next   blockchain.IndexManager

	// pending is the size of the blocks that may wait during a handoff.
	pending int

	// mu guards the fields below.
	mu     sync.RWMutex
	store  *indexstore.Store
	loader *indexstore.Loader

	// spoiled is whether the store has got blocks of two chains from a
	// handoff, so that it has to be built again.
	spoiled bool
}

var (
	_ blockchain.IndexManager  = (*StoreIndex)(nil)
	_ blockchain.HandoffIndex  = (*StoreIndex)(nil)
	_ blockchain.HandoffSyncer = (*StoreIndex)(nil)
)

// NewStoreIndex returns an index in a directory. It is opened by Init or by
// PrepareHandoff, and must be closed. Next may be nil.
func NewStoreIndex(dir string, db database.DB, params *chaincfg.Params,
	addrs bool, next blockchain.IndexManager) *StoreIndex {

	return &StoreIndex{
		db: db, params: params, dir: dir, addrs: addrs, next: next,
		pending: indexstore.DefaultPending,
	}
}

// open opens the store. The caller holds mu.
func (idx *StoreIndex) open(opts indexstore.Options) error {
	opts.Addrs = idx.addrs
	store, err := indexstore.Open(idx.dir, opts)
	if errors.Is(err, indexstore.ErrOptions) ||
		errors.Is(err, indexstore.ErrVersion) {

		log.Infof("Building the index store in %s again: %v", idx.dir,
			err)
		if err := indexstore.Remove(idx.dir); err != nil {
			return err
		}
		store, err = indexstore.Open(idx.dir, opts)
	}
	if err != nil {
		return fmt.Errorf("unable to open the index store in %s: %w. "+
			"If its files are damaged, it can be deleted, and is "+
			"built again then", idx.dir, err)
	}
	idx.store = store

	return nil
}

// SetMemory tells the index how much memory the machine has. With little of it, fewer
// blocks wait in memory during a handoff. It must be called before PrepareHandoff.
func (idx *StoreIndex) SetMemory(bytes uint64) {
	idx.pending = int(min(indexstore.DefaultPending, max(bytes/64, 16<<20)))
}

// Close closes the store.
func (idx *StoreIndex) Close() error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.store == nil {
		return nil
	}
	err := idx.store.Close()
	idx.store, idx.loader = nil, nil

	return err
}

// Stats returns numbers about the store.
func (idx *StoreIndex) Stats() (indexstore.Stats, error) {
	store, err := idx.current()
	if err != nil {
		return indexstore.Stats{}, err
	}

	return store.Stats(), nil
}

func (idx *StoreIndex) current() (*indexstore.Store, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.store == nil {
		return nil, errNoStore
	}

	return idx.store, nil
}

// Init opens the store, drops the blocks that are not in the main chain, and adds
// the ones that are missing.
//
// This is part of the blockchain.IndexManager interface.
func (idx *StoreIndex) Init(chain *blockchain.BlockChain,
	interrupt <-chan struct{}) error {

	if idx.next != nil {
		if err := idx.next.Init(chain, interrupt); err != nil {
			return err
		}
	}
	idx.mu.Lock()
	err := idx.open(indexstore.DefaultOptions())
	store := idx.store
	idx.mu.Unlock()
	if err != nil {
		return err
	}

	best := chain.BestSnapshot().Height
	end := min(store.End(), best+1)

	// All blocks are compared, and not only the newest ones. After handoffs to
	// two chains, of which none was finished with this index, a block of the
	// wrong one may be below others that are right.
	var failed error
	err = store.EachHash(func(height int32, ours chainhash.Hash) bool {
		if height >= end {
			return false
		}
		theirs, err := chain.BlockHashByHeight(height)
		if err != nil {
			failed = err
			return false
		}
		if ours != *theirs {
			end = height
			return false
		}

		return true
	})
	if err := cmp.Or(err, failed); err != nil {
		return err
	}
	if removed := store.End() - end; removed > 0 {
		log.Infof("Removing %d blocks from the index store that are "+
			"not in the main chain", removed)
		if err := store.Truncate(end); err != nil {
			return err
		}
	}
	if end == best+1 {
		return nil
	}

	log.Infof("Catching up the index store from height %d to %d", end-1,
		best)
	if best-end > bulkBlocks {
		store.SetPolicy(indexstore.BulkPolicy())
		defer store.SetPolicy(indexstore.DefaultPolicy())
	}
	var (
		mu       sync.Mutex
		progress = newBlockProgressLogger("Indexed", log)
	)
	err = store.Extend(best+1, runtime.GOMAXPROCS(0),
		func(height int32) (*indexstore.Block, error) {
			if interruptRequested(interrupt) {
				return nil, errInterruptRequested
			}
			block, err := chain.BlockByHeight(height)
			if err != nil {
				return nil, err
			}
			var spent []blockchain.SpentTxOut
			if store.Addrs() && height > 0 {
				spent, err = chain.FetchSpendJournal(block)
				if err != nil {
					return nil, err
				}
			}
			mu.Lock()
			progress.LogBlockHeight(block)
			mu.Unlock()

			return StoreBlock(store.Salt(), idx.params, block,
				spent, store.Addrs())
		})
	if err != nil {
		return err
	}
	log.Infof("The index store has caught up to height %d", best)

	return nil
}

// ConnectBlock adds a block at the end of the main chain.
//
// This is part of the blockchain.IndexManager interface.
func (idx *StoreIndex) ConnectBlock(dbTx database.Tx, block *btcutil.Block,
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
	height := block.Height()
	if store.End() > height {
		if err := store.Truncate(height); err != nil {
			return err
		}
	}
	prev, ok, err := store.BlockHash(height - 1)
	if err != nil {
		return err
	}
	if !ok || prev != block.MsgBlock().Header.PrevBlock {
		return AssertError(fmt.Sprintf("the index store doesn't have "+
			"the block before %v", block.Hash()))
	}
	b, err := StoreBlock(store.Salt(), idx.params, block, spent,
		store.Addrs())
	if err != nil {
		return err
	}
	p, err := store.Prepare(b)
	if err != nil {
		return err
	}

	return store.Connect(p)
}

// DisconnectBlock removes the last block of the main chain.
//
// This is part of the blockchain.IndexManager interface.
func (idx *StoreIndex) DisconnectBlock(dbTx database.Tx, block *btcutil.Block,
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

// PrepareHandoff opens the store for blocks in any order.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *StoreIndex) PrepareHandoff(database.Tx) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.loader != nil {
		return nil
	}
	opts := indexstore.DefaultOptions()
	opts.Bulk, opts.Policy = true, indexstore.BulkPolicy()
	if err := idx.open(opts); err != nil {
		return err
	}
	loader, err := indexstore.NewLoader(idx.store, idx.pending)
	if err != nil {
		return err
	}
	idx.loader, idx.spoiled = loader, false

	genesis := btcutil.NewBlock(idx.params.GenesisBlock)
	genesis.SetHeight(0)

	return idx.load(genesis, nil)
}

// load adds a block to the loader. The caller holds mu.
func (idx *StoreIndex) load(block *btcutil.Block,
	spent []blockchain.SpentTxOut) error {

	if idx.loader == nil {
		return errNoStore
	}
	if idx.spoiled {
		return nil
	}
	b, err := StoreBlock(idx.store.Salt(), idx.params, block, spent,
		idx.store.Addrs())
	if err != nil {
		return err
	}
	p, err := idx.store.Prepare(b)
	if err != nil {
		return err
	}

	return idx.loader.Add(p)
}

// HandoffBlock adds a block. There is nothing left to store in the database.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *StoreIndex) HandoffBlock(block *btcutil.Block,
	spent []blockchain.SpentTxOut) (func(database.Tx) error, int, error) {

	idx.mu.RLock()
	err := idx.load(block, spent)
	idx.mu.RUnlock()
	if errors.Is(err, indexstore.ErrOrder) {
		// An earlier handoff was to another chain. That is so rare that
		// it isn't worth to sort out which blocks can stay.
		log.Warnf("The index store has blocks of another chain, and "+
			"will be built again: %v", err)
		idx.mu.Lock()
		idx.spoiled = true
		idx.mu.Unlock()
		err = nil
	}

	return func(database.Tx) error { return nil }, 0, err
}

// SyncHandoff makes everything durable that HandoffBlock has added.
//
// This is part of the blockchain.HandoffSyncer interface.
func (idx *StoreIndex) SyncHandoff() error {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.loader == nil {
		return errNoStore
	}

	return idx.loader.Sync()
}

// HasHandoffBlock returns whether a block was added. The index can't be used
// together with pruning, so nobody asks.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *StoreIndex) HasHandoffBlock(database.Tx, *chainhash.Hash) bool {
	return false
}

// FinishHandoff makes the store durable and closes it. Init opens it again, and adds
// the blocks from the first one on that is missing, if there is any.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *StoreIndex) FinishHandoff(_ database.Tx, blocks []chainhash.Hash) (
	int32, error) {

	if err := idx.SyncHandoff(); err != nil {
		return 0, err
	}
	idx.mu.RLock()
	stats, spoiled := idx.store.Stats(), idx.spoiled
	last, complete := int32(-1), true
	for i := range blocks {
		hash, ok := idx.loader.Hash(int32(i))
		if ok && hash != blocks[i] {
			// This block is from an earlier handoff to another
			// chain, and the one for this chain was done without
			// the index.
			spoiled = true
			break
		}
		complete = complete && ok
		if complete {
			last = int32(i)
		}
	}
	idx.mu.RUnlock()
	if spoiled {
		last = -1
	}
	log.Infof("Built the index of %d transactions and %d addresses during "+
		"the sync, %d MB in %d files", stats.Txs, stats.Addrs,
		stats.DiskBytes>>20, stats.Runs)
	if err := idx.Close(); err != nil {
		return 0, err
	}
	if spoiled {
		if err := indexstore.Remove(idx.dir); err != nil {
			return 0, err
		}
	}

	return last, nil
}

// StoreBlock returns what an indexstore.Store needs to know about a block and the
// outputs that it spends. These are only needed for the addresses.
func StoreBlock(salt *indexstore.Salt, params *chaincfg.Params,
	block *btcutil.Block, spent []blockchain.SpentTxOut, addrs bool) (
	*indexstore.Block, error) {

	raw, err := block.Bytes()
	if err != nil {
		return nil, err
	}
	starts, err := indexstore.TxStarts(raw)
	if err != nil {
		return nil, err
	}
	txs := block.Transactions()
	if len(starts) != len(txs) {
		return nil, AssertError("block has another number of " +
			"transactions than its bytes")
	}
	b := &indexstore.Block{
		Height: block.Height(), Hash: *block.Hash(),
		Size: uint32(len(raw)), Txs: make([]indexstore.Tx, len(txs)),
	}
	outputs := len(spent)
	for i, tx := range txs {
		b.Txs[i] = indexstore.Tx{ID: *tx.Hash(), Start: starts[i]}
		outputs += len(tx.MsgTx().TxOut)
	}
	if !addrs {
		return b, nil
	}

	b.Addrs = make([]indexstore.AddrRef, 0, outputs)
	for i, tx := range txs {
		add := func(key []byte) {
			b.Addrs = append(b.Addrs, indexstore.AddrRef{
				Addr: salt.AddrHash(key), Tx: uint32(i),
			})
		}
		if i > 0 {
			inputs := len(tx.MsgTx().TxIn)
			if inputs > len(spent) {
				return nil, AssertError("block spends more " +
					"outputs than were given")
			}
			for k := range spent[:inputs] {
				scriptKeys(spent[k].PkScript, params, add)
			}
			spent = spent[inputs:]
		}
		for _, out := range tx.MsgTx().TxOut {
			scriptKeys(out.PkScript, params, add)
		}
	}

	return b, nil
}

// scriptKeys calls f with everything that the transactions of a script are listed
// under. That is the SHA-256 of the script, which is how Electrum and Esplora name
// it. A script that has addresses in it, but isn't the one that pays to them, is
// also listed under their names, so that a public key or multisig script is found
// by the address of each of its keys. OP_RETURN outputs can't be spent and are left
// out. The key is only valid during the call.
func scriptKeys(script []byte, params *chaincfg.Params, f func(key []byte)) {
	if len(script) > 0 && script[0] == txscript.OP_RETURN {
		return
	}
	hash := sha256.Sum256(script)
	f(hash[:])

	// These are nearly all scripts, and a lookup of the address derives them.
	if txscript.IsPayToPubKeyHash(script) ||
		txscript.IsPayToScriptHash(script) ||
		txscript.IsPayToWitnessPubKeyHash(script) ||
		txscript.IsPayToWitnessScriptHash(script) ||
		txscript.IsPayToTaproot(script) {

		return
	}

	_, addrs, _, err := txscript.ExtractPkScriptAddrs(script, params)
	if err != nil {
		return
	}
	var name [33]byte
	for _, addr := range addrs {
		if kind, data := addrName(addr); data != nil {
			name[0] = kind
			f(name[:1+copy(name[1:], data)])
		}
	}
}

// addrKeys returns what the transactions of an address are listed under. These are
// the same transactions as an AddrIndex has for it.
func addrKeys(addr address.Address) ([][]byte, error) {
	kind, data := addrName(addr)
	if data == nil {
		return nil, errUnsupportedAddressType
	}

	// A public key stands for its hash here.
	if key, ok := addr.(*address.AddressPubKey); ok {
		addr = key.AddressPubKeyHash()
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(script)
	keys := [][]byte{hash[:]}

	// Only public key hashes are also found in other scripts.
	if kind == addrKeyTypePubKeyHash {
		keys = append(keys, append([]byte{kind}, data...))
	}

	return keys, nil
}

// addrName returns the two parts of the name of an address, or no data if the type
// isn't supported.
func addrName(addr address.Address) (byte, []byte) {
	switch addr := addr.(type) {
	case *address.AddressWitnessScriptHash:
		return addrKeyTypeWitnessScriptHash, addr.ScriptAddress()

	case *address.AddressTaproot:
		return addrKeyTypeTaprootPubKey, addr.ScriptAddress()
	}
	key, err := addrToKey(addr)
	if err != nil {
		return 0, nil
	}

	return key[0], key[1:]
}

// fetcher returns a function that reads parts of blocks.
func fetcher(dbTx database.Tx) indexstore.Fetch {
	return func(r indexstore.Region) ([]byte, error) {
		return dbTx.FetchBlockRegion(&database.BlockRegion{
			Hash: &r.Block, Offset: r.Off, Len: r.Len,
		})
	}
}

// txRegion returns where a transaction is, or nil if it isn't in the main chain.
func (idx *StoreIndex) txRegion(id *chainhash.Hash) (*database.BlockRegion,
	error) {

	store, err := idx.current()
	if err != nil {
		return nil, err
	}
	snap, err := store.Snapshot()
	if err != nil {
		return nil, err
	}
	defer snap.Release()

	var region *database.BlockRegion
	err = idx.db.View(func(dbTx database.Tx) error {
		at, raw, err := snap.Tx(id, fetcher(dbTx))
		if raw != nil {
			region = &database.BlockRegion{
				Hash: &at.Block, Offset: at.Off, Len: at.Len,
			}
		}

		return err
	})

	return region, err
}

// addrRegions does the work of AddrIndex.TxRegionsForAddress.
func (idx *StoreIndex) addrRegions(dbTx database.Tx, addr address.Address,
	skip, count uint32, reverse bool) ([]database.BlockRegion, uint32,
	error) {

	keys, err := addrKeys(addr)
	if err != nil {
		return nil, 0, err
	}
	store, err := idx.current()
	if err != nil {
		return nil, 0, err
	}
	snap, err := store.Snapshot()
	if err != nil {
		return nil, 0, err
	}
	defer snap.Release()

	hashes := make([]indexstore.AddrHash, len(keys))
	for i, key := range keys {
		hashes[i] = store.Salt().AddrHash(key)
	}
	txs, skipped, err := snap.AddrTxs(
		hashes[0], int(skip), int(count), reverse, hashes[1:]...,
	)
	if err != nil {
		return nil, 0, err
	}
	regions := make([]database.BlockRegion, len(txs))
	resolve := func(dbTx database.Tx) error {
		fetch := fetcher(dbTx)
		for i := range txs {
			at, _, err := txs[i].Resolve(fetch)
			if err != nil {
				return err
			}
			regions[i] = database.BlockRegion{
				Hash: &at.Block, Offset: at.Off, Len: at.Len,
			}
		}

		return nil
	}
	if dbTx != nil {
		err = resolve(dbTx)
	} else {
		err = idx.db.View(resolve)
	}

	return regions, uint32(skipped), err
}

// NewStoreTxIndex returns a transaction index that looks things up in a store.
func NewStoreTxIndex(idx *StoreIndex) *TxIndex {
	return &TxIndex{db: idx.db, store: idx}
}

// NewStoreAddrIndex returns an address index that looks things up in a store.
func NewStoreAddrIndex(idx *StoreIndex) *AddrIndex {
	a := NewAddrIndex(idx.db, idx.params)
	a.store = idx

	return a
}

// DropStoreIndex deletes the store in a directory, if there is one.
func DropStoreIndex(dir string) error {
	if _, err := os.Stat(filepath.Clean(dir)); os.IsNotExist(err) {
		return nil
	}
	log.Infof("Deleting the index store in %s", dir)

	return indexstore.Remove(dir)
}
