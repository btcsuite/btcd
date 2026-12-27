// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// maxRecentCoins limits the lookups that a coinSet remembers. That is
	// more than the inputs of a few blocks.
	maxRecentCoins = 100_000

	// hashScanBatch is the number of outputs that fetchByHash looks up at
	// once.
	hashScanBatch = 4096
)

// coinStoreKeyName is set in a database that was made with Config.CoinStoreForNew,
// so that it uses the coin store without any option.
var coinStoreKeyName = []byte("coinstoredefault")

// CoinStoreByDefault returns whether a database records that its UTXO set is in a
// coin store. See Config.CoinStoreForNew.
func CoinStoreByDefault(db database.DB) (bool, error) {
	var recorded bool
	err := db.View(func(dbTx database.Tx) error {
		recorded = dbTx.Metadata().Get(coinStoreKeyName) != nil
		return nil
	})

	return recorded, err
}

// coinDir returns the directory of the coin store to use, or an empty string.
func (b *BlockChain) coinDir(config *Config) (string, error) {
	if config.CoinDir != "" || config.DefaultCoinDir == "" {
		return config.CoinDir, nil
	}
	recorded, err := CoinStoreByDefault(b.db)
	if err != nil || !recorded {
		return "", err
	}

	return config.DefaultCoinDir, nil
}

// coinSet keeps the coins of a chain in a coinstore.Store instead of the
// database.
//
// The two are not updated in one transaction. What keeps them together is an
// order: the block that the store on disk belongs to is always part of the chain
// that the database would have after a crash, and the database has the blocks
// that follow it. So a start only has to connect those again.
//
//   - A block is connected to the store after the transaction that connects it
//     to the chain. The store holds it in memory, and has the database flushed
//     before it writes the block to disk.
//   - A block is removed from the store before the transaction that disconnects
//     it from the chain.
//
// See formal/tla/coinset. The chain lock guards all changes.
type coinSet struct {
	store *coinstore.Store
	dir   string

	// next is what the block does that connectBlock is about to connect.
	next *coinstore.Block

	// fail is set when the chain and the store have come apart in memory. A
	// restart brings them together again.
	fail error

	// recent has the coins that were found for the validation of a block, so
	// that they aren't looked up again when it is connected. It is empty
	// after every change of the tip.
	mu     sync.Mutex
	recent map[wire.OutPoint]coinstore.Coin
}

func newCoinSet(store *coinstore.Store, dir string) *coinSet {
	return &coinSet{
		store: store, dir: dir,
		recent: make(map[wire.OutPoint]coinstore.Coin),
	}
}

// openCoinStore opens the store in a directory. It has the database flushed
// before any block leaves memory.
func openCoinStore(dir string, db database.DB) (*coinstore.Store, error) {
	flusher, ok := db.(database.Flusher)
	if !ok {
		return nil, errors.New("the coin store needs a database that " +
			"can be flushed")
	}
	opts := coinstore.DefaultOptions()
	opts.BeforeBury = flusher.Flush

	return coinstore.Open(dir, opts)
}

// lookup returns the coins for outpoints. If keep is set, a lookup of the same
// ones before the next change of the tip is cheaper.
func (c *coinSet) lookup(ops []wire.OutPoint, keep bool) ([]coinstore.Coin,
	error) {

	if c.fail != nil {
		return nil, c.fail
	}
	var (
		coins   = make([]coinstore.Coin, len(ops))
		missing []wire.OutPoint
		index   []int
	)
	c.mu.Lock()
	for i := range ops {
		coin, ok := c.recent[ops[i]]
		if ok {
			coins[i] = coin
			continue
		}
		missing = append(missing, ops[i])
		index = append(index, i)
	}
	c.mu.Unlock()
	if len(missing) == 0 {
		return coins, nil
	}
	found := make([]coinstore.Coin, len(missing))
	if err := c.store.Fetch(missing, found); err != nil {
		return nil, err
	}
	for i, at := range index {
		coins[at] = found[i]
	}
	if !keep {
		return coins, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.recent) > maxRecentCoins {
		clear(c.recent)
	}
	for i := range found {
		// Peers can ask for any number of coins that don't exist.
		if found[i].Found {
			c.recent[missing[i]] = found[i]
		}
	}

	return coins, nil
}

// entry decodes a coin. It returns nil if there is none.
func (c *coinSet) entry(op *wire.OutPoint, coin *coinstore.Coin) (*UtxoEntry,
	error) {

	if !coin.Found {
		return nil, nil
	}
	entry, err := deserializeUtxoEntry(coin.Value)
	if err != nil {
		return nil, fmt.Errorf("corrupt coin %v: %w", op, err)
	}

	return entry, nil
}

// fetchEntries does what the method of utxoCache does.
func (c *coinSet) fetchEntries(ops []wire.OutPoint, keep bool) ([]*UtxoEntry,
	error) {

	coins, err := c.lookup(ops, keep)
	if err != nil {
		return nil, err
	}
	entries := make([]*UtxoEntry, len(ops))
	for i := range ops {
		entries[i], err = c.entry(&ops[i], &coins[i])
		if err != nil {
			return nil, err
		}
	}

	return entries, nil
}

// fetchByHash returns any unspent output of a transaction, or nil. The store has
// no order by transaction, so it is asked for all outputs that there can be. That
// takes a fraction of a second, and is only needed for spend journal entries that
// very old versions have written.
func (c *coinSet) fetchByHash(hash *chainhash.Hash) (*UtxoEntry, error) {
	ops := make([]wire.OutPoint, 0, hashScanBatch)
	for next := uint32(0); next < MaxOutputsPerBlock; {
		ops = ops[:0]
		for len(ops) < hashScanBatch && next < MaxOutputsPerBlock {
			ops = append(ops, wire.OutPoint{Hash: *hash, Index: next})
			next++
		}
		entries, err := c.fetchEntries(ops, false)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry != nil {
				return entry, nil
			}
		}
	}

	return nil, nil
}

// prepare works out what a block does to the coins, for a later call of connect.
// The spent outputs are appended to stxos in the order of the inputs, unless it
// is nil. Nothing changes yet.
func (c *coinSet) prepare(block *btcutil.Block, stxos *[]SpentTxOut) error {
	header := &block.MsgBlock().Header
	next := &coinstore.Block{
		Height: block.Height(), Hash: *block.Hash(),
		Prev: header.PrevBlock,
	}

	// Find out which coins have to be there. An input may spend the output
	// of an earlier transaction in the block. The outputs of a coinbase are
	// looked up as well, since two of them on mainnet have replaced others.
	type output struct {
		out      *wire.TxOut
		coinBase bool
		spent    bool
	}
	var (
		txs     = block.Transactions()
		made    = make(map[wire.OutPoint]*output)
		order   []wire.OutPoint
		outside []wire.OutPoint
	)
	for i, tx := range txs {
		coinBase := i == 0 && IsCoinBase(tx)
		if !coinBase {
			for _, in := range tx.MsgTx().TxIn {
				if _, ok := made[in.PreviousOutPoint]; !ok {
					outside = append(
						outside, in.PreviousOutPoint,
					)
				}
			}
		}
		op := wire.OutPoint{Hash: *tx.Hash()}
		for j, out := range tx.MsgTx().TxOut {
			if txscript.IsUnspendable(out.PkScript) {
				continue
			}
			op.Index = uint32(j)
			made[op] = &output{out: out, coinBase: coinBase}
			order = append(order, op)
			if coinBase {
				outside = append(outside, op)
			}
		}
	}
	coins, err := c.lookup(outside, false)
	if err != nil {
		return err
	}
	found := make(map[wire.OutPoint]*coinstore.Coin, len(outside))
	for i := range outside {
		if coins[i].Found {
			found[outside[i]] = &coins[i]
		}
	}

	// Now go through the block again in order. What is spent is taken out,
	// so nothing can be spent twice.
	clear(made)
	at := 0
	for i, tx := range txs {
		coinBase := i == 0 && IsCoinBase(tx)
		for _, in := range tx.MsgTx().TxIn {
			if coinBase {
				break
			}
			op := in.PreviousOutPoint
			var spent SpentTxOut
			if o := made[op]; o != nil && !o.spent {
				o.spent = true
				spent = SpentTxOut{
					Amount: o.out.Value, PkScript: o.out.PkScript,
					Height: next.Height, IsCoinBase: o.coinBase,
				}
			} else if coin := found[op]; o == nil && coin != nil {
				delete(found, op)
				next.Spends = append(next.Spends, coinstore.Spend{
					Outpoint: op, Loc: coin.Loc,
				})
				entry, err := c.entry(&op, coin)
				if err != nil {
					return err
				}
				spent = SpentTxOut{
					Amount:     entry.Amount(),
					PkScript:   entry.PkScript(),
					Height:     entry.BlockHeight(),
					IsCoinBase: entry.IsCoinBase(),
				}
			} else {
				return AssertError(fmt.Sprintf("missing input %v",
					op))
			}
			if stxos != nil {
				*stxos = append(*stxos, spent)
			}
		}
		hash := *tx.Hash()
		for ; at < len(order) && order[at].Hash == hash; at++ {
			op := order[at]
			made[op] = &output{
				out:      tx.MsgTx().TxOut[op.Index],
				coinBase: coinBase,
			}
			if coin := found[op]; coinBase && coin != nil {
				delete(found, op)
				next.Spends = append(next.Spends, coinstore.Spend{
					Outpoint: op, Loc: coin.Loc,
				})
			}
		}
	}
	for _, op := range order {
		o := made[op]
		if o.spent {
			continue
		}
		entry := NewUtxoEntry(o.out, next.Height, o.coinBase)
		value, err := serializeUtxoEntry(entry)
		if err != nil {
			return err
		}
		next.Creates = append(next.Creates, coinstore.Create{
			Outpoint: op, Value: value,
		})
	}
	c.next = next

	return nil
}

// connect adds the block that prepare was called for last. It must be called
// after the database has committed the block.
func (c *coinSet) connect(hash *chainhash.Hash) error {
	next := c.next
	c.next = nil
	if next == nil || next.Hash != *hash {
		return c.changed(AssertError(fmt.Sprintf("the coins of block %v "+
			"were not prepared", hash)))
	}

	return c.changed(c.store.Connect(next))
}

// disconnect removes the newest block. The view must have the changes that this
// makes, and nothing else. It must be called before the database commits the
// change. If that fails, broken must be called.
func (c *coinSet) disconnect(block *btcutil.Block, prev *chainhash.Hash,
	view *UtxoViewpoint) error {

	if c.fail != nil {
		return c.fail
	}
	height, hash := c.store.Tip()
	if hash != *block.Hash() {
		return AssertError(fmt.Sprintf("the coins are those after "+
			"block %v and not %v", hash, block.Hash()))
	}
	err := c.store.Disconnect()
	if !errors.Is(err, coinstore.ErrBuried) {
		return c.changed(err)
	}

	// The view also has outputs that the block has spent itself, which the
	// store never got.
	undo := &coinstore.Block{Height: height, Hash: hash, Prev: *prev}
	var gone []wire.OutPoint
	for op, entry := range view.entries {
		if entry == nil || !entry.isModified() {
			continue
		}
		gone = append(gone, op)
		if entry.IsSpent() {
			continue
		}
		value, err := serializeUtxoEntry(entry)
		if err != nil {
			return err
		}
		undo.Creates = append(undo.Creates, coinstore.Create{
			Outpoint: op, Value: value,
		})
	}
	coins, err := c.lookup(gone, false)
	if err != nil {
		return err
	}
	for i := range gone {
		if coins[i].Found {
			undo.Spends = append(undo.Spends, coinstore.Spend{
				Outpoint: gone[i], Loc: coins[i].Loc,
			})
		}
	}

	return c.changed(c.store.Undo(undo))
}

// changed is called with the outcome of every change of the store.
func (c *coinSet) changed(err error) error {
	c.mu.Lock()
	clear(c.recent)
	c.mu.Unlock()
	if err != nil {
		c.broken(err)
	}

	return err
}

// broken makes the coins unusable until the next start, because the chain and the
// store are no longer at the same block.
func (c *coinSet) broken(err error) {
	if c.fail == nil {
		c.fail = fmt.Errorf("the coins can't be used until btcd is "+
			"started again: %w", err)
	}
}

// memoryUsage returns the number of bytes that the store holds in memory.
func (c *coinSet) memoryUsage() uint64 {
	st := c.store.Stats()

	return uint64(st.IndexBytes + st.WindowBytes)
}

// blockAt returns the block of the best chain with a hash, or nil, and whether
// the blocks after it can be connected again.
func (b *BlockChain) blockAt(hash *chainhash.Hash) (*blockNode, bool, error) {
	node := b.index.LookupNode(hash)
	if node == nil || !b.bestChain.Contains(node) {
		return nil, false, nil
	}
	next := b.bestChain.Next(node)
	if next == nil {
		return node, true, nil
	}

	// The first sync gets blocks in any order, so pruning may have left some
	// that are older than those it has removed.
	has := true
	err := b.db.View(func(dbTx database.Tx) error {
		pruned, err := dbTx.BeenPruned()
		if err != nil || !pruned {
			return err
		}
		for ; next != nil && has && err == nil; next = b.bestChain.Next(next) {
			has, err = dbTx.HasBlock(&next.hash)
		}

		return err
	})

	return node, has, err
}

// openCoins opens the coin store in a directory, and makes it from the UTXO set
// in the database if there is none that can be used. The blocks that it lacks are
// connected later by replayCoins.
//
// A store that belongs to another block than the best chain is the work of an
// interrupted handoff if the chain is at its genesis block. With resume, it is
// kept for NewHandoff.
func (b *BlockChain) openCoins(dir string, rebuild, resume bool,
	interrupt <-chan struct{}) error {

	// A database without this record is one from before there was a cache,
	// whose UTXO set is that of the best block. The record has to be there
	// before the chain goes on without the set.
	tip := b.bestChain.Tip()
	err := b.db.Update(func(dbTx database.Tx) error {
		if dbFetchUtxoStateConsistency(dbTx) != nil {
			return nil
		}

		return dbPutUtxoStateConsistency(dbTx, &tip.hash)
	})
	if err != nil {
		return err
	}

	if rebuild && tip.height > 0 {
		if err := b.checkReplay(interrupt); err != nil {
			return err
		}
		log.Infof("Rebuilding the coin store from genesis to height %d",
			tip.height)
		if err := coinstore.Remove(dir); err != nil {
			return err
		}
		store, err := coinstore.New(
			dir, b.bestChain.Genesis().hash,
			coinstore.DefaultOptions(),
		)
		if err != nil {
			return err
		}
		if err := store.Close(); err != nil {
			return err
		}
	}

	store, err := openCoinStore(dir, b.db)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := b.convertCoins(dir, interrupt); err != nil {
			return err
		}
		store, err = openCoinStore(dir, b.db)
		if err != nil {
			return err
		}

	case err != nil:
		return fmt.Errorf("coin store in %s: %w. With "+
			"--rebuildutxoset it is made again from the blocks",
			dir, err)
	}

	_, hash := store.Buried()
	node, usable, err := b.blockAt(&hash)
	if err != nil {
		return errors.Join(err, store.Close())
	}
	switch {
	case usable:

	case resume && node == nil && tip.height == 0:
		b.handoff, b.handoffStore = true, true

	default:
		// The chain has gone on without the store.
		if err := store.Close(); err != nil {
			return err
		}
		err := b.checkConvertible()
		if err != nil {
			return fmt.Errorf("the coin store in %s belongs to block "+
				"%v, from where the chain can't go on: %w", dir,
				hash, err)
		}
		log.Infof("The coin store belongs to block %v, from where the "+
			"chain can't go on, so it is made again", hash)
		if err := coinstore.Remove(dir); err != nil {
			return err
		}
		if err := b.convertCoins(dir, interrupt); err != nil {
			return err
		}
		if store, err = openCoinStore(dir, b.db); err != nil {
			return err
		}
	}
	b.utxoCache.coins = newCoinSet(store, dir)

	return nil
}

// checkConvertible returns why the UTXO set in the database can't become a coin
// store, or nil.
func (b *BlockChain) checkConvertible() error {
	var raw []byte
	err := b.db.View(func(dbTx database.Tx) error {
		raw = dbFetchUtxoStateConsistency(dbTx)
		return nil
	})
	if err != nil {
		return err
	}

	// A set that is partly cleared will be that of the genesis block.
	hash := b.bestChain.Genesis().hash
	if string(raw) != utxoClearing {
		if err := hash.SetBytes(raw); err != nil {
			return err
		}
	}
	node, usable, err := b.blockAt(&hash)
	switch {
	case err != nil:
		return err

	case node == nil:
		return fmt.Errorf("the UTXO set in the database belongs to block "+
			"%v, which is not in the best chain. --rebuildutxoset "+
			"makes it again from the blocks", hash)

	case !usable:
		return fmt.Errorf("the UTXO set in the database is the one at "+
			"height %d, and the blocks after that were pruned",
			node.height)
	}

	return nil
}

// convertCoins makes a coin store from the UTXO set in the database, which stays
// as it is.
func (b *BlockChain) convertCoins(dir string, interrupt <-chan struct{}) error {
	if err := b.checkConvertible(); err != nil {
		return err
	}
	var clearing bool
	err := b.db.View(func(dbTx database.Tx) error {
		clearing = string(dbFetchUtxoStateConsistency(dbTx)) ==
			utxoClearing
		return nil
	})
	if err != nil {
		return err
	}
	if clearing {
		if err := b.clearUtxoSet(interrupt); err != nil {
			return err
		}
	}

	// The store must not be ahead of the database after a crash.
	if flusher, ok := b.db.(database.Flusher); ok {
		if err := flusher.Flush(); err != nil {
			return err
		}
	}
	start := time.Now()
	total := 0
	err = ConvertCoins(b.db, dir, func(coins int) error {
		total = coins
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
		if coins == convertStep {
			log.Infof("Copying the UTXO set to the coin store in "+
				"%s. This happens once", dir)
		}
		if coins%(10*convertStep) == 0 {
			log.Infof("Read %d million coins", coins/1_000_000)
		}

		return nil
	})
	if err != nil {
		return err
	}
	if total > 0 {
		log.Infof("The coin store is ready after %v. The UTXO set in the "+
			"database stays, and is no longer updated",
			time.Since(start).Round(time.Second))
	}

	return nil
}

// replayCoins connects the blocks to the coin store that it lacks after a start.
func (b *BlockChain) replayCoins(tip *blockNode, interrupt <-chan struct{}) error {
	c := b.utxoCache.coins
	_, hash := c.store.Tip()
	node, _, err := b.blockAt(&hash)
	if err != nil {
		return err
	}
	if node == nil {
		return AssertError(fmt.Sprintf("the coin store belongs to block "+
			"%v, which is not in the best chain", hash))
	}
	if node.height < tip.height {
		log.Infof("Connecting %d blocks to the coin store, from height %d "+
			"on", tip.height-node.height, node.height+1)
	}
	last := time.Now()
	for node.height < tip.height {
		if interruptRequested(interrupt) {
			return errInterruptRequested
		}
		node = b.bestChain.Next(node)
		var block *btcutil.Block
		err := b.db.View(func(dbTx database.Tx) error {
			var err error
			block, err = dbFetchBlockByNode(dbTx, node)
			return err
		})
		if err != nil {
			return err
		}
		if err := c.prepare(block, nil); err != nil {
			return err
		}
		if err := c.connect(&node.hash); err != nil {
			return err
		}
		if time.Since(last) > 10*time.Second {
			last = time.Now()
			log.Infof("The coin store is at height %d of %d",
				node.height, tip.height)
		}
	}

	return nil
}

// Close stops what the chain does in the background, and must be called before
// its database is closed. The chain can't be used afterwards.
//
// This function is safe for concurrent access.
func (b *BlockChain) Close() error {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()
	if b.utxoCache.coins == nil {
		return nil
	}

	return b.utxoCache.coins.store.Close()
}
