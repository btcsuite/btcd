// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// handoffBlockBatch is the number of bytes of blocks and spend journal
	// entries that are stored in one database transaction.
	handoffBlockBatch = 32 << 20

	// handoffQueue is the number of bytes that may wait to be stored.
	handoffQueue = 128 << 20

	// handoffCoinBatch is the number of coins that LoadCoins stores in one
	// database transaction.
	handoffCoinBatch = 50_000

	// handoffCoinSize is about the memory that a coin takes up while it
	// waits to be written.
	handoffCoinSize = 160
)

// handoffCoinsKeyName is the key for a serialized handoffCoins.
var handoffCoinsKeyName = []byte("handoffcoins")

// handoffCoins says which part of the UTXO set an interrupted LoadCoins has
// written.
type handoffCoins struct {
	// tip is the block after which the set is the one that was written.
	tip chainhash.Hash

	// next is the first byte of a key that is not written yet. All coins
	// with a lower one are.
	next int

	// first is the first key of the set. Whoever empties the set starts
	// there. So if the key is gone, others may be too. An older version of
	// btcd would do that without removing this record.
	first []byte
}

func (c *handoffCoins) serialize() []byte {
	return slices.Concat(c.tip[:], []byte{byte(c.next)}, c.first)
}

// fetchHandoffCoins returns how far an interrupted LoadCoins got, or nil if
// there is nothing to go on from.
func (b *BlockChain) fetchHandoffCoins() (*handoffCoins, error) {
	if b.bestChain.Tip().height != 0 {
		return nil, nil
	}

	var coins *handoffCoins
	err := b.db.View(func(dbTx database.Tx) error {
		meta := dbTx.Metadata()
		row := meta.Get(handoffCoinsKeyName)
		if len(row) <= chainhash.HashSize+1 ||
			string(dbFetchUtxoStateConsistency(dbTx)) != utxoClearing {

			return nil
		}
		c := &handoffCoins{
			next:  int(row[chainhash.HashSize]),
			first: slices.Clone(row[chainhash.HashSize+1:]),
		}
		copy(c.tip[:], row)
		cursor := meta.Bucket(utxoSetBucketName).Cursor()
		if cursor.First() && bytes.Equal(cursor.Key(), c.first) {
			coins = c
		}

		return nil
	})

	return coins, err
}

// errHandoff is returned for changes to a chain whose state is being replaced.
var errHandoff = errors.New("a handoff is in progress")

// errHandoffOver is returned by the methods of a Handoff that has ended.
var errHandoffOver = errors.New("the handoff is over")

// Handoff moves a chain to the state after a later block of the best header
// chain, which the caller has computed and validated in another way than by
// connecting the blocks one by one.
//
// The parts of the new state may be written in any order while they are still
// being validated:
//
//   - StoreBlock and PutSpent write blocks and spend journal entries. Without an
//     entry in the block index they mean nothing to the chain. If it gets there
//     on its own, it overwrites the entries and takes the blocks as they are,
//     which are thus not in the order of the chain.
//   - LoadCoins writes the UTXO set, if possible past the cache of the database,
//     so that it doesn't hold up the other writes. It first marks the set as unusable, with
//     the same mark that an interrupted rebuild of the set leaves behind. New
//     empties a set that has this mark.
//   - Commit then writes the block index, the best state, the end of the indexes
//     and the consistency hash of the UTXO set in one transaction.
//
// A chain that is past its genesis block, which only one with a coin store can
// be, takes what the new blocks do to its coins instead of the whole set.
// LoadCoins then only keeps it, and Commit applies it to the store after the
// database has the new blocks on disk. If that is interrupted, the chain is
// ahead of the store, and New connects the blocks to it as after any crash. See
// formal/tla/catchup.
//
// Otherwise, if the chain has a coin store, LoadCoins replaces it. The store then belongs to a
// block that the chain doesn't have until Commit, and New either keeps it for
// another handoff or empties it.
//
// Otherwise LoadCoins also records how far it is. A chain that is opened with
// ResumeHandoff keeps the coins, and another handoff to the same block only adds the
// rest.
//
// The database applies transactions in order, and the mark is durable before any
// coin that bypasses its cache, so after a crash the chain is
// either at the genesis block with no coins, or at the new tip with all of them.
// See formal/tla/handoff.
//
// From NewHandoff on until Commit or Abort, the chain rejects blocks and does
// not invalidate or reconsider any.
type Handoff struct {
	chain *BlockChain
	tip   *blockNode
	HandoffConfig

	// from is the block that the chain is at, and delta what LoadCoins was
	// given if that is not the genesis block.
	from  *blockNode
	delta *coindelta.Delta

	// numTxns has the number of transactions of each block that PutSpent was
	// called for, and zero for the others.
	numTxns []atomic.Uint32

	// coins is what LoadCoins goes on from, and loaded whether all coins
	// have been written.
	coins  *handoffCoins
	loaded bool

	// replaced is whether the coin store of the chain, if it has one, is no
	// longer that of the genesis block.
	replaced bool

	// over is whether Commit has succeeded or Abort was called. From then on
	// the chain may be anywhere, and must not be touched. It is guarded by
	// the lock of the chain.
	over bool

	// The writer stores blocks and spend journal entries. It puts all that
	// have come in the meantime into one transaction, so that the callers
	// don't take turns with each other, nor with LoadCoins, for the lock of
	// the database. mu guards these fields, and changed is signaled for all
	// of them.
	mu      sync.Mutex
	changed *sync.Cond
	queue   []handoffWrite

	// queued is the size of the writes that are not done yet, including the
	// ones that have left the queue.
	queued int
	closed bool
	err    error
	done   chan struct{}
}

// HandoffConfig has the optional parts of a Handoff.
type HandoffConfig struct {
	// Indexes are filled by the handoff.
	Indexes []HandoffIndex

	// PruneTarget is the size in bytes that Prune tries to keep the block
	// files under. If it is zero, all blocks stay.
	PruneTarget uint64
}

// HandoffIndex is an index that a Handoff fills while the blocks are still being
// validated, instead of leaving that to the index manager afterwards.
type HandoffIndex interface {
	// PrepareHandoff creates the index if it doesn't exist.
	PrepareHandoff(dbTx database.Tx) error

	// HandoffBlock computes the entries for a block that don't depend on
	// other blocks. It returns them as a function that stores them, and about
	// how many bytes they have. It is called in any order and concurrently,
	// and again for a block whose entries may be stored already.
	HandoffBlock(block *btcutil.Block, spent []SpentTxOut) (
		func(dbTx database.Tx) error, int, error)

	// HasHandoffBlock returns whether the entries for a block are stored.
	HasHandoffBlock(dbTx database.Tx, hash *chainhash.Hash) bool

	// FinishHandoff adds the rest, and moves the index to the last of the
	// blocks, which are the ones of the chain by height. Entries are missing
	// if an earlier Handoff did without the index. Then it stops before the
	// first such block, and the index manager does the others. It returns
	// the height that the index is at.
	FinishHandoff(dbTx database.Tx, blocks []chainhash.Hash) (int32, error)
}

// HandoffSyncer is a HandoffIndex that stores its entries by itself, outside of the
// database.
type HandoffSyncer interface {
	// SyncHandoff makes the entries of all blocks durable whose HandoffBlock
	// has returned.
	SyncHandoff() error
}

// handoffWrite is a block, or what is derived from it, on its way to the database.
type handoffWrite struct {
	// block is nil for a journal entry. The size of its serialization, or of
	// the entries in indexes, is bytes. Without a node either, there is
	// nothing to write.
	block *btcutil.Block
	bytes int

	node    *blockNode
	spent   []byte
	txns    uint32
	indexes []func(dbTx database.Tx) error

	// written is closed after the transaction. It may be nil.
	written chan struct{}
}

func (w *handoffWrite) size() int {
	// Rows cost memory in the database, even if they are empty.
	return w.bytes + len(w.spent) + 256
}

// NewHandoff starts a handoff of the state after the block at height tip of the
// best header chain.
//
// The database must hold no state but that of the genesis block, or the chain
// must have a coin store and its best block must be an ancestor of the one at
// tip. The chain must not prune or maintain indexes. Both can be switched on
// when it is opened again. A handoff from the genesis block can do them by
// itself.
//
// This function is safe for concurrent access.
func (b *BlockChain) NewHandoff(tip int32, cfg HandoffConfig) (*Handoff, error) {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	from := b.bestChain.Tip()
	switch {
	case b.handoff && b.handoffCoins == nil && !b.handoffStore:
		return nil, errHandoff

	case b.indexManager != nil || b.pruneTarget != 0:
		return nil, errors.New("handoff to a chain with indexes or " +
			"pruning")

	case from.height != 0 && b.utxoCache.coins == nil:
		return nil, fmt.Errorf("handoff to a chain that is at height "+
			"%d already: %w", from.height, ErrNoCoinStore)

	case from.height != 0 && (len(cfg.Indexes) > 0 || cfg.PruneTarget != 0):
		return nil, errors.New("a handoff can only prune and index " +
			"from the genesis block")
	}
	node := b.bestHeader.NodeByHeight(tip)
	if tip < 1 || node == nil {
		return nil, fmt.Errorf("no header at height %d", tip)
	}
	if from.height != 0 && (tip <= from.height ||
		node.Ancestor(from.height) != from) {

		return nil, fmt.Errorf("block %v is not after the best block "+
			"%v", node.hash, from.hash)
	}
	for n := node; n != nil; n = n.parent {
		if b.index.NodeStatus(n).KnownInvalid() {
			return nil, fmt.Errorf("handoff to a block after the "+
				"invalid block %v", n.hash)
		}
	}

	loaded := false
	coins := b.handoffCoins
	if coins != nil && coins.tip != node.hash {
		if err := b.clearUtxoSet(nil); err != nil {
			return nil, err
		}
		coins = nil
	}
	err := b.db.View(func(dbTx database.Tx) error {
		pruned, err := dbTx.BeenPruned()
		if err != nil {
			return err
		}
		if from.height != 0 {
			return nil
		}
		if pruned && cfg.PruneTarget == 0 {
			return errors.New("handoff to a pruned database")
		}
		if coins == nil && dbTx.Metadata().Bucket(utxoSetBucketName).
			Cursor().First() {

			return errors.New("handoff to a chain that has coins")
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(cfg.Indexes) > 0 {
		err := b.db.Update(func(dbTx database.Tx) error {
			for _, index := range cfg.Indexes {
				err := index.PrepareHandoff(dbTx)
				if err != nil {
					return err
				}
			}

			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if b.handoffStore {
		// An earlier handoff was interrupted before Commit.
		_, hash := b.utxoCache.coins.store.Buried()
		loaded = hash == node.hash
		if !loaded {
			if err := b.emptyCoinStore(); err != nil {
				return nil, err
			}
		}
	}
	b.handoff, b.handoffCoins, b.handoffStore = true, nil, false

	// An orphan would be taken for known when it comes again, but nothing
	// connects it after its parent any more.
	for _, orphan := range b.orphans {
		b.removeOrphanBlock(orphan)
	}
	b.oldestOrphan = nil

	h := &Handoff{
		chain: b, tip: node, from: from, coins: coins,
		HandoffConfig: cfg,
		loaded:        loaded, replaced: loaded,
		numTxns: make([]atomic.Uint32, tip+1),
		done:    make(chan struct{}),
	}
	h.changed = sync.NewCond(&h.mu)
	go h.write()

	return h, nil
}

// put queues a write, and waits until there is room for it.
func (h *Handoff) put(w handoffWrite) error {
	size := w.size()
	h.mu.Lock()
	defer h.mu.Unlock()

	for h.err == nil && !h.closed && h.queued > 0 &&
		h.queued+size > handoffQueue {

		h.changed.Wait()
	}
	switch {
	case h.err != nil:
		return h.err
	case h.closed:
		return errHandoffOver
	}
	h.queue = append(h.queue, w)
	h.queued += size
	h.changed.Broadcast()

	return nil
}

// write runs the writer until the queue is closed and empty, or a write fails.
func (h *Handoff) write() {
	defer close(h.done)
	for {
		h.mu.Lock()
		for len(h.queue) == 0 && !h.closed {
			h.changed.Wait()
		}
		batch, size := h.queue, 0
		for i := range batch {
			size += batch[i].size()
			if size >= handoffBlockBatch {
				batch = batch[:i+1]
				break
			}
		}
		h.queue = h.queue[len(batch):]
		h.mu.Unlock()
		if len(batch) == 0 {
			return
		}

		err := h.chain.db.Update(func(dbTx database.Tx) error {
			for i := range batch {
				w := &batch[i]
				var err error
				switch {
				case w.block != nil:
					err = dbStoreBlock(dbTx, w.block)
				case w.node != nil:
					err = dbPutSerializedSpent(
						dbTx, &w.node.hash, w.spent,
						h.chain.spendFiles,
					)
				}
				for _, store := range w.indexes {
					err = cmp.Or(err, store(dbTx))
				}
				if err != nil {
					return err
				}
			}

			return nil
		})

		h.mu.Lock()
		h.err = err
		h.queued -= size
		h.changed.Broadcast()
		h.mu.Unlock()
		if err != nil {
			return
		}
		for i := range batch {
			w := &batch[i]
			if w.node != nil {
				h.numTxns[w.node.height].Store(w.txns)
			}
			if w.written != nil {
				close(w.written)
			}
			batch[i] = handoffWrite{}
		}
	}
}

// finishWrites ends the writer after everything that was queued.
func (h *Handoff) finishWrites() error {
	h.mu.Lock()
	h.closed = true
	h.changed.Broadcast()
	h.mu.Unlock()
	<-h.done

	return h.err
}

// Abort ends the handoff without moving the chain. What it wrote stays in the
// database. The chain can't be used any more if coins were loaded; New repairs
// it. This does nothing if the handoff is over already.
//
// This function MUST NOT be called concurrently with other methods.
func (h *Handoff) Abort() error {
	writeErr := h.finishWrites()
	h.chain.chainLock.Lock()
	defer h.chain.chainLock.Unlock()
	if h.over {
		return nil
	}
	h.over = true

	var clean bool
	err := h.chain.db.View(func(dbTx database.Tx) error {
		clean = !h.replaced && string(
			dbFetchUtxoStateConsistency(dbTx)) != utxoClearing
		return nil
	})
	if err != nil {
		return err
	}
	if clean {
		h.chain.handoff = false
	}

	return writeErr
}

// StoreBlock stores a block, unless it is there already. The caller must have
// checked that it is exactly the block that its header commits to, witnesses
// included. If wait is false, the block may not be readable yet when the method
// returns, and a failure is reported by a later call.
//
// This function is safe for concurrent access.
func (h *Handoff) StoreBlock(block *btcutil.Block, wait bool) error {
	raw, err := block.Bytes()
	if err != nil {
		return err
	}

	// The database needs only the hash and the bytes. The transactions would
	// take up more memory than the queue counts.
	header := block.MsgBlock().Header
	w := handoffWrite{block: btcutil.NewBlockFromBlockAndBytes(
		&wire.MsgBlock{Header: header}, raw,
	), bytes: len(raw)}
	if !wait {
		return h.put(w)
	}

	return h.putAndWait(w)
}

// putAndWait queues a write and returns after its transaction.
func (h *Handoff) putAndWait(w handoffWrite) error {
	w.written = make(chan struct{})
	if err := h.put(w); err != nil {
		return err
	}
	select {
	case <-w.written:
		return nil

	case <-h.done:
	}

	// The writer may have ended after it was done with this block.
	select {
	case <-w.written:
		return nil
	default:
		return h.err
	}
}

// Sync makes everything durable whose StoreBlock or PutSpent has returned. An
// error may also come from one of these.
//
// This function is safe for concurrent access.
func (h *Handoff) Sync() error {
	flusher, ok := h.chain.db.(database.Flusher)
	if !ok {
		return errors.New("the database can't be flushed")
	}

	for _, index := range h.Indexes {
		if syncer, ok := index.(HandoffSyncer); ok {
			if err := syncer.SyncHandoff(); err != nil {
				return err
			}
		}
	}

	// An empty write comes after all that was queued before.
	if err := h.putAndWait(handoffWrite{}); err != nil {
		return err
	}

	return flusher.Flush()
}

// Restore takes the place of PutSpent for a block whose outputs an earlier
// Handoff to a chain with this block has stored. That one's Sync must have
// returned afterwards. The block has the given number of transactions.
//
// It fails for a pruning Handoff with an index that the earlier one did without,
// because the block may be gone then.
//
// This function is safe for concurrent access.
func (h *Handoff) Restore(height int32, txns uint32) error {
	if height <= h.from.height || height > h.tip.height {
		return fmt.Errorf("no block at height %d in the handoff", height)
	}
	if h.PruneTarget != 0 && len(h.Indexes) > 0 {
		hash := h.tip.Ancestor(height).hash
		err := h.chain.db.View(func(dbTx database.Tx) error {
			for _, index := range h.Indexes {
				if !index.HasHandoffBlock(dbTx, &hash) {
					return fmt.Errorf("an index lacks the "+
						"block at height %d", height)
				}
			}

			return nil
		})
		if err != nil {
			return err
		}
	}
	h.numTxns[height].Store(txns)

	return nil
}

// HasBlock returns whether a block is stored.
//
// This function is safe for concurrent access.
func (h *Handoff) HasBlock(hash *chainhash.Hash) (bool, error) {
	var has bool
	err := h.chain.db.View(func(dbTx database.Tx) error {
		var err error
		has, err = dbTx.HasBlock(hash)
		return err
	})

	return has, err
}

// FetchBlock returns the serialization of a stored block.
//
// This function is safe for concurrent access.
func (h *Handoff) FetchBlock(hash *chainhash.Hash) ([]byte, error) {
	var raw []byte
	err := h.chain.db.View(func(dbTx database.Tx) error {
		var err error
		raw, err = dbTx.FetchBlock(hash)
		return err
	})

	return raw, err
}

// PutSpent stores the outputs that a block spends, in the order of the inputs,
// and what the indexes derive from them. It must be called once for every block up to the tip. A failure to write them
// may be reported by a later call.
//
// This function is safe for concurrent access.
func (h *Handoff) PutSpent(block *btcutil.Block, spent []SpentTxOut) error {
	node := h.tip.Ancestor(block.Height())
	if node == nil || node.height <= h.from.height ||
		node.hash != *block.Hash() {

		return fmt.Errorf("block %v at height %d is not in the chain "+
			"of the handoff", block.Hash(), block.Height())
	}
	if len(spent) != countSpentOutputs(block) {
		return AssertError(fmt.Sprintf("block %v spends %d outputs, "+
			"not %d", block.Hash(), countSpentOutputs(block),
			len(spent)))
	}

	w := handoffWrite{
		node: node, spent: serializeSpendJournalEntry(spent),
		txns: uint32(len(block.Transactions())),
	}
	for _, index := range h.Indexes {
		store, size, err := index.HandoffBlock(block, spent)
		if err != nil {
			return err
		}
		w.indexes = append(w.indexes, store)
		w.bytes += size
	}

	return h.put(w)
}

// Prune deletes the oldest block files, with the spend journal entries of their
// blocks, until the target of the configuration is reached. It keeps every file
// from the first one on that has a block for which done returns false, or one of
// the last blocks that a pruned chain has to have. By returning true, the caller
// says that it doesn't need the block even after a crash. This does nothing
// without a target.
//
// This function is safe for concurrent access.
func (h *Handoff) Prune(done func(height int32) bool) error {
	if h.PruneTarget == 0 {
		return nil
	}

	var retain []chainhash.Hash
	for n := h.tip; n.height > 0; n = n.parent {
		if h.keeps(n.height) || !done(n.height) {
			retain = append(retain, n.hash)
		}
	}

	return h.chain.db.Update(func(dbTx database.Tx) error {
		deleted, err := dbTx.PruneBlocks(h.PruneTarget, retain)
		if err != nil || len(deleted) == 0 {
			return err
		}

		// The chain is still at the genesis block, and New reads that.
		genesis := btcutil.NewBlock(h.chain.chainParams.GenesisBlock)
		if err := dbStoreBlock(dbTx, genesis); err != nil {
			return err
		}

		return dbPruneSpendJournalEntry(dbTx, deleted)
	})
}

// keeps returns whether a block must be there at the end.
func (h *Handoff) keeps(height int32) bool {
	return h.PruneTarget == 0 || height > h.tip.height-minPruneBlocksToKeep
}

// coinRow is a row of the UTXO bucket.
type coinRow struct {
	// order has the first bytes of the key as a number. The keys of two rows
	// hardly ever share them, so a sort can do without the data.
	order uint64

	// data is the key, which ends at keyLen, and then the value.
	data   []byte
	keyLen int
}

func (r *coinRow) key() []byte { return r.data[:r.keyLen] }

func (r *coinRow) value() []byte { return r.data[r.keyLen:] }

// compareCoinRows orders rows by their keys.
func compareCoinRows(a, b coinRow) int {
	if c := cmp.Compare(a.order, b.order); c != 0 {
		return c
	}

	return bytes.Compare(a.key(), b.key())
}

// coinRange has the sorted rows of the UTXO bucket whose keys start with a byte from
// lo on, with a slice for each value of that byte.
type coinRange struct {
	lo   int
	rows [][]coinRow
}

const (
	// maxCoinRow is more than the size of a row without its script.
	maxCoinRow = chainhash.HashSize + 4*binary.MaxVarintLen64

	// coinRowChunk is the size of the pieces of memory that hold rows. It has
	// room for the largest script.
	coinRowChunk = 256 << 10
)

// appendCoin appends what serializeUtxoEntry returns for a coin.
func appendCoin(b []byte, coin *coindelta.Coin) []byte {
	code := uint64(coin.Height) << 1
	if coin.CoinBase {
		code |= 1
	}
	amount := uint64(coin.Value)
	start := len(b)
	end := start + serializeSizeVLQ(code) +
		compressedTxOutSize(amount, coin.PkScript)
	b = slices.Grow(b, end-start)[:end]
	n := putVLQ(b[start:], code)
	putCompressedTxOut(b[start+n:], amount, coin.PkScript)

	return b
}

// LoadCoins stores the UTXO set, which must be the one after the tip, or for a
// chain that is past its genesis block the delta of the blocks after the best
// one, whose spends must all be of coins of the chain. That delta must stay open
// until Commit. The blocks
// may still be under validation, since only Commit puts the set to use. It holds
// about twice memory bytes of coins at a time, besides what the database caches, and
// reads the whole set as often as that takes. If the chain was opened with
// ResumeHandoff, the coins that an interrupted call has written are left out.
//
// This function MUST NOT be called concurrently with other methods, except for
// StoreBlock and PutSpent.
func (h *Handoff) LoadCoins(ctx context.Context, utxos *coindelta.Delta,
	workers int, memory int64) error {

	if h.from.height != 0 {
		if utxos.From() != h.from.height+1 ||
			utxos.To() != h.tip.height+1 {

			return fmt.Errorf("the delta of blocks %d to %d is not "+
				"that of the blocks %d to %d", utxos.From(),
				utxos.To()-1, h.from.height+1, h.tip.height)
		}
		h.delta, h.loaded = utxos, true

		return nil
	}
	if utxos.From() != 0 || utxos.To() != h.tip.height+1 ||
		utxos.NumSpends() != 0 {

		return fmt.Errorf("the delta of blocks %d to %d with %d "+
			"spends is not the UTXO set at height %d", utxos.From(),
			utxos.To()-1, utxos.NumSpends(), h.tip.height)
	}
	h.chain.chainLock.RLock()
	over := h.over
	h.chain.chainLock.RUnlock()
	if over {
		return errHandoffOver
	}
	if h.chain.utxoCache.coins != nil {
		return h.buildCoinStore(ctx, utxos, workers, memory)
	}

	err := h.chain.db.Update(func(dbTx database.Tx) error {
		meta := dbTx.Metadata()
		if h.coins == nil {
			err := meta.Delete(handoffCoinsKeyName)
			if err != nil {
				return err
			}
		}

		return meta.Put(utxoStateConsistencyKeyName,
			[]byte(utxoClearing))
	})
	if err != nil {
		return err
	}

	// The set is sorted by a salted hash, but the database wants its keys in
	// order: then it never has to merge what was written before. So sort by
	// key, one range of keys after the other. Keys start with a transaction
	// ID, of which the first byte is evenly distributed.
	const prefixes = 256
	size := int64(utxos.NumCreates()) * handoffCoinSize
	passes := min(size/max(memory, 1)+1, prefixes)
	start := 0
	if h.coins != nil {
		start = h.coins.next
		log.Infof("The first %d of %d parts of the UTXO set are "+
			"stored already", start, prefixes)
	}

	// Read each range while the one before it is written. As the channel has no
	// buffer, there are never more than these two in memory.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg      sync.WaitGroup
		readErr error
		ranges  = make(chan coinRange)
	)
	wg.Go(func() {
		defer close(ranges)
		for pass := range passes {
			lo := max(start, int(pass*prefixes/passes))
			hi := int((pass + 1) * prefixes / passes)
			if lo >= hi {
				continue
			}
			var rows [][]coinRow
			rows, readErr = readCoins(ctx, utxos, workers, lo, hi)
			if readErr != nil {
				return
			}
			select {
			case ranges <- coinRange{lo, rows}:
			case <-ctx.Done():
				readErr = ctx.Err()
				return
			}
		}
	})
	var writeErr error
	for r := range ranges {
		if writeErr = h.storeRange(ctx, r); writeErr != nil {
			cancel()
			break
		}
	}
	wg.Wait()
	if err := cmp.Or(writeErr, readErr); err != nil {
		return err
	}
	h.loaded = true

	return nil
}

// emptyCoinStore replaces the coin store of a chain by that of the genesis block.
func (b *BlockChain) emptyCoinStore() error {
	c := b.utxoCache.coins
	if err := c.store.Close(); err != nil {
		return err
	}
	if err := coinstore.Remove(c.dir); err != nil {
		return err
	}
	store, err := coinstore.New(
		c.dir, b.bestChain.Genesis().hash, coinstore.DefaultOptions(),
	)
	if err != nil {
		return err
	}
	if err := store.Close(); err != nil {
		return err
	}
	if store, err = openCoinStore(c.dir, b.db); err != nil {
		return err
	}
	b.utxoCache.coins = newCoinSet(store, c.dir)

	return nil
}

// buildCoinStore does the work of LoadCoins for a chain with a coin store. The
// delta is sorted the way that the store is, so the coins are only copied.
func (h *Handoff) buildCoinStore(ctx context.Context, utxos *coindelta.Delta,
	workers int, memory int64) error {

	if h.loaded {
		log.Infof("The coin store is complete already")
		return nil
	}
	b := h.chain
	c := b.utxoCache.coins
	b.chainLock.Lock()
	h.replaced = true
	c.broken(errHandoff)
	err := cmp.Or(c.store.Close(), coinstore.Remove(c.dir))
	b.chainLock.Unlock()
	if err != nil {
		return err
	}

	// Every worker has the hashes of the coins in a shard of the store in memory.
	need := int64(utxos.NumCreates())*8/coinstore.NumShards + 1
	workers = int(min(int64(workers), max(memory/need, 1)))

	const each = coindelta.NumShards / coinstore.NumShards
	err = coinstore.Build(c.dir, utxos.Salt(), h.tip.height, h.tip.hash,
		workers, func(shard int, add func(*wire.OutPoint, []byte) error) error {

			n := 0
			var value []byte
			put := func(op wire.OutPoint, coin coindelta.Coin) error {
				if n++; n%4096 == 0 && ctx.Err() != nil {
					return ctx.Err()
				}

				// See readCoins.
				if txscript.IsUnspendable(coin.PkScript) {
					return nil
				}
				value = appendCoin(value[:0], &coin)

				return add(&op, value)
			}
			for i := shard * each; i < (shard+1)*each; i++ {
				err := cmp.Or(ctx.Err(), utxos.ForEachCoinIn(i, put))
				if err != nil {
					return err
				}
			}

			return nil
		})
	if err != nil {
		return err
	}
	store, err := openCoinStore(c.dir, b.db)
	if err != nil {
		return err
	}
	b.chainLock.Lock()
	b.utxoCache.coins = newCoinSet(store, c.dir)
	b.chainLock.Unlock()
	h.loaded = true

	return nil
}

// readCoins returns the rows of the coins whose keys start with a byte in [lo, hi).
// There is a sorted slice for each such byte.
func readCoins(ctx context.Context, utxos *coindelta.Delta, workers, lo,
	hi int) ([][]coinRow, error) {

	// Collect the rows of each prefix from all shards.
	type bucket struct {
		sync.Mutex
		parts [][]coinRow
	}
	buckets := make([]bucket, hi-lo)

	err := forEachIndex(ctx, workers, coindelta.NumShards, func(i int) error {
		found := make([][]coinRow, hi-lo)

		// The rows are cut from larger pieces of memory.
		var data []byte
		err := utxos.ForEachCoinIn(i, func(op wire.OutPoint,
			coin coindelta.Coin) error {

			// The delta follows Bitcoin Core in what it keeps, and
			// this set must be the one that btcd would have built.
			prefix := int(op.Hash[0])
			if prefix < lo || prefix >= hi ||
				txscript.IsUnspendable(coin.PkScript) {

				return nil
			}
			if cap(data)-len(data) < maxCoinRow+len(coin.PkScript) {
				data = make([]byte, 0, coinRowChunk)
			}
			start := len(data)
			key := outpointKey(op)
			data = append(data, *key...)
			recycleOutpointKey(key)
			keyLen := len(data) - start
			data = appendCoin(data, &coin)
			found[prefix-lo] = append(found[prefix-lo], coinRow{
				binary.BigEndian.Uint64(op.Hash[:]),
				data[start:len(data):len(data)], keyLen,
			})

			return nil
		})
		if err != nil {
			return err
		}
		for j, rows := range found {
			buckets[j].Lock()
			buckets[j].parts = append(buckets[j].parts, rows)
			buckets[j].Unlock()
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	sorted := make([][]coinRow, len(buckets))
	err = forEachIndex(ctx, workers, len(buckets), func(i int) error {
		sorted[i] = slices.Concat(buckets[i].parts...)
		buckets[i].parts = nil
		slices.SortFunc(sorted[i], compareCoinRows)
		return nil
	})
	if err != nil {
		return nil, err
	}

	return sorted, nil
}

// storeRange stores the coins of a range, and records the progress every few
// prefixes. Writing coins again does no harm, so the record may lag behind, but it
// never comes first.
func (h *Handoff) storeRange(ctx context.Context, r coinRange) error {
	const step = 8
	next := r.lo
	for rows := range slices.Chunk(r.rows, step) {
		if err := h.storeCoins(ctx, rows); err != nil {
			return err
		}
		next += len(rows)
		if err := h.coinsStored(rows, next); err != nil {
			return err
		}
		clear(rows)
	}

	return nil
}

// coinsStored records that all coins whose keys start with a byte below next are
// written. The last ones that were are in rows.
func (h *Handoff) coinsStored(rows [][]coinRow, next int) error {
	if h.coins == nil {
		h.coins = &handoffCoins{tip: h.tip.hash}
	}
	for i := 0; i < len(rows) && h.coins.first == nil; i++ {
		if len(rows[i]) > 0 {
			h.coins.first = slices.Clone(rows[i][0].key())
		}
	}

	// The record has no room for the end, where little is left to do, and
	// is of no use without a coin.
	h.coins.next = next
	if next > 255 || h.coins.first == nil {
		return nil
	}

	return h.chain.db.Update(func(dbTx database.Tx) error {
		return dbTx.Metadata().Put(
			handoffCoinsKeyName, h.coins.serialize(),
		)
	})
}

// storeCoins writes sorted rows into the UTXO set.
func (h *Handoff) storeCoins(ctx context.Context, rows [][]coinRow) error {
	if loader, ok := h.chain.db.(database.BulkLoader); ok {
		err := loader.BulkLoad([][]byte{utxoSetBucketName},
			func(yield func(key, value []byte) bool) {
				for _, part := range rows {
					for _, row := range part {
						if !yield(row.key(), row.value()) {
							return
						}
					}
					if ctx.Err() != nil {
						return
					}
				}
			})

		return cmp.Or(ctx.Err(), err)
	}

	for _, part := range rows {
		for batch := range slices.Chunk(part, handoffCoinBatch) {
			if err := ctx.Err(); err != nil {
				return err
			}
			err := h.chain.db.Update(func(dbTx database.Tx) error {
				utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
				for _, row := range batch {
					err := utxos.Put(row.key(), row.value())
					if err != nil {
						return err
					}
				}

				return nil
			})
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// forEachIndex runs task(0) to task(n-1) on the given number of goroutines, and
// returns the first error by index.
func forEachIndex(ctx context.Context, workers, n int,
	task func(int) error) error {

	var (
		wg   sync.WaitGroup
		next atomic.Int64
		stop atomic.Bool
		errs = make([]error, n)
	)
	for range max(workers, 1) {
		wg.Go(func() {
			for !stop.Load() {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				errs[i] = ctx.Err()
				if errs[i] == nil {
					errs[i] = task(i)
				}
				if errs[i] != nil {
					stop.Store(true)
				}
			}
		})
	}
	wg.Wait()

	return cmp.Or(errs...)
}

// Commit moves the chain to the tip of the handoff, from where it can go on like
// any other. By calling it, the caller vouches that all blocks are valid. They
// must all be stored, but for the ones that Prune deletes. The tip is final once the database has been flushed, which
// is the case when it is closed.
//
// This function MUST NOT be called concurrently with other methods.
func (h *Handoff) Commit() error {
	if !h.loaded {
		return errors.New("handoff without coins")
	}
	if err := h.finishWrites(); err != nil {
		return err
	}
	// These are the blocks that are new to the chain.
	first := h.from.height + 1
	nodes := make([]*blockNode, h.tip.height+1-first)
	for n := h.tip; n.height >= first; n = n.parent {
		nodes[n.height-first] = n
	}

	// The genesis block has one transaction.
	totalTxns := uint64(1)
	if h.from.height != 0 {
		totalTxns = h.chain.BestSnapshot().TotalTxns
	}
	for _, n := range nodes {
		num := h.numTxns[n.height].Load()
		if num == 0 {
			return fmt.Errorf("no spent outputs for the block at "+
				"height %d", n.height)
		}
		totalTxns += uint64(num)
	}

	b := h.chain
	b.chainLock.Lock()
	defer b.chainLock.Unlock()
	if h.over {
		return errHandoffOver
	}

	var state *BestState
	const status = statusDataStored | statusValid | statusHeaderStored
	err := b.db.Update(func(dbTx database.Tx) error {
		block, err := dbFetchBlockByNode(dbTx, h.tip)
		if err != nil {
			return err
		}
		state = newBestState(h.tip,
			uint64(block.MsgBlock().SerializeSize()),
			uint64(GetBlockWeight(block)),
			uint64(len(block.Transactions())), totalTxns,
			CalcPastMedianTime(h.tip))

		for _, n := range nodes {
			has, err := dbTx.HasBlock(&n.hash)
			if err != nil {
				return err
			}
			if !has && h.keeps(n.height) {
				return fmt.Errorf("the block at height %d is "+
					"not stored", n.height)
			}

			// The node gets its status once this is committed.
			stored := *n
			stored.status = status
			if err := dbStoreBlockNode(dbTx, &stored); err != nil {
				return err
			}
			err = dbPutBlockIndex(dbTx, &n.hash, n.height)
			if err != nil {
				return err
			}
		}
		// A handoff with indexes starts at the genesis block, so these
		// are all hashes of the chain by height.
		hashes := []chainhash.Hash{h.from.hash}
		for _, n := range nodes {
			hashes = append(hashes, n.hash)
		}
		for _, index := range h.Indexes {
			height, err := index.FinishHandoff(dbTx, hashes)
			if err != nil {
				return err
			}
			if height < h.tip.height && h.PruneTarget != 0 {
				return fmt.Errorf("an index lacks the block at "+
					"height %d", height+1)
			}
		}
		if err := dbPutBestState(dbTx, state, h.tip.workSum); err != nil {
			return err
		}

		if b.utxoCache.coins != nil {
			// The set in the database stays that of the genesis
			// block, which is empty.
			return nil
		}
		err = dbTx.Metadata().Delete(handoffCoinsKeyName)
		if err != nil {
			return err
		}

		return dbPutUtxoStateConsistency(dbTx, &h.tip.hash)
	})
	if err != nil {
		return err
	}

	b.index.Lock()
	for _, n := range nodes {
		n.status = status
	}
	b.index.Unlock()
	b.bestChain.SetTip(h.tip)
	b.stateLock.Lock()
	b.stateSnapshot = state
	b.stateLock.Unlock()

	// Nothing was cached at the genesis block, neither coins nor misses, but
	// the search for the last checkpoint starts over.
	b.utxoCache.lastFlushHash = h.tip.hash
	b.checkpointNode, b.nextCheckpoint = nil, nil
	b.handoff = false
	h.over = true
	if h.delta == nil {
		return nil
	}

	// The chain has the blocks now, and the coin store has to follow. If it
	// can't, the next start connects them to it.
	err = b.applyDelta(context.Background(), h.delta, h.tip.hash)

	return b.utxoCache.coins.changed(err)
}
