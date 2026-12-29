// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// ErrNoCoinStore is returned for what only a chain with a coin store can do.
var ErrNoCoinStore = errors.New("the chain has no coin store")

// TipCoins reads the coins after the best block of a chain that has a coin
// store, for a caller that validates the blocks which follow by itself. It
// keeps showing the same coins while the chain stays where it is and after. It
// is safe for concurrent use.
type TipCoins struct {
	height int32
	hash   chainhash.Hash
	salt   coindelta.Salt
	snap   *coinstore.Snapshot
}

// TipCoins returns the coins after the best block. Release frees them.
//
// This function is safe for concurrent access.
func (b *BlockChain) TipCoins() (*TipCoins, error) {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	c := b.utxoCache.coins
	switch {
	case c == nil:
		return nil, ErrNoCoinStore

	case c.fail != nil:
		return nil, c.fail

	case b.handoffStore:
		return nil, errHandoff
	}
	tip := b.bestChain.Tip()
	if _, hash := c.store.Tip(); hash != tip.hash {
		return nil, AssertError(fmt.Sprintf("the coins are those "+
			"after block %v and not %v", hash, tip.hash))
	}
	snap, err := c.store.Snapshot()
	if err != nil {
		return nil, err
	}

	return &TipCoins{tip.height, tip.hash, c.store.Salt(), snap}, nil
}

// Height returns the height of the block that the coins are those after.
func (t *TipCoins) Height() int32 { return t.height }

// Hash returns its hash.
func (t *TipCoins) Hash() chainhash.Hash { return t.hash }

// Salt returns the salt that the coin store sorts by. A delta with the same one
// can be applied to the store shard by shard.
func (t *TipCoins) Salt() coindelta.Salt { return t.salt }

// Fetch looks up coins. It sets found, and the coin if there is one, for each
// outpoint. Coins that don't exist almost never cause a read.
func (t *TipCoins) Fetch(ops []wire.OutPoint, coins []coindelta.Coin,
	found []bool) error {

	stored := make([]coinstore.Coin, len(ops))
	if err := t.snap.Fetch(ops, stored); err != nil {
		return err
	}
	for i := range stored {
		found[i] = stored[i].Found
		if !found[i] {
			continue
		}
		entry, err := deserializeUtxoEntry(stored[i].Value)
		if err != nil {
			return fmt.Errorf("corrupt coin %v: %w", ops[i], err)
		}
		coins[i] = coindelta.Coin{
			Value:    entry.Amount(),
			Height:   entry.BlockHeight(),
			CoinBase: entry.IsCoinBase(),
			PkScript: entry.PkScript(),
		}
	}

	return nil
}

// Release frees the coins.
func (t *TipCoins) Release() { t.snap.Release() }

// applyDelta moves the coin store from the best block of the chain to the last
// one of utxos, which has what the blocks in between do to the coins. The
// database must have these blocks as part of the best chain already.
func (b *BlockChain) applyDelta(ctx context.Context, utxos *coindelta.Delta,
	hash chainhash.Hash) error {

	// The store must never be ahead of the chain on disk. It may lag, and
	// then the next start connects the blocks to it.
	flusher, ok := b.db.(database.Flusher)
	if !ok {
		return errors.New("the database can't be flushed")
	}
	if err := flusher.Flush(); err != nil {
		return err
	}

	const each = coindelta.NumShards / coinstore.NumShards
	store := b.utxoCache.coins.store

	return store.Apply(utxos.To()-1, hash, func(shard int) (
		[]wire.OutPoint, []coinstore.Create, error) {

		var (
			spends  []wire.OutPoint
			creates []coinstore.Create
			values  []byte
		)
		for i := shard * each; i < (shard+1)*each; i++ {
			err := ctx.Err()
			if err != nil {
				return nil, nil, err
			}
			err = utxos.ForEachSpendIn(i, func(op wire.OutPoint,
				_ coindelta.Spender) error {

				spends = append(spends, op)
				return nil
			})
			if err != nil {
				return nil, nil, err
			}
			err = utxos.ForEachCoinIn(i, func(op wire.OutPoint,
				coin coindelta.Coin) error {

				// See readCoins.
				if txscript.IsUnspendable(coin.PkScript) {
					return nil
				}
				if cap(values)-len(values) <
					maxCoinRow+len(coin.PkScript) {

					values = make([]byte, 0, coinRowChunk)
				}
				start := len(values)
				values = appendCoin(values, &coin)
				creates = append(creates, coinstore.Create{
					Outpoint: op,
					Value: values[start:len(values):len(
						values)],
				})

				return nil
			})
			if err != nil {
				return nil, nil, err
			}
		}

		return spends, creates, nil
	})
}

// FetchBestBlockTime returns the time in the header of the best block of a
// database, or the zero time if it has no chain yet.
func FetchBestBlockTime(db database.DB) (time.Time, error) {
	var t time.Time
	err := db.View(func(dbTx database.Tx) error {
		row := dbTx.Metadata().Get(chainStateKeyName)
		if row == nil {
			return nil
		}
		state, err := deserializeBestChainState(row)
		if err != nil {
			return err
		}
		raw, err := dbTx.FetchBlockHeader(&state.hash)
		if err != nil {
			return err
		}
		var header wire.BlockHeader
		if err := header.Deserialize(bytes.NewReader(raw)); err != nil {
			return err
		}
		t = header.Timestamp

		return nil
	})

	return t, err
}

// DisconnectStale removes the blocks from the end of the best chain that are not
// part of the best header chain, and returns how many. It does nothing to the
// others.
//
// The caller should only do this when the best header chain is far ahead, since
// none of its blocks is checked here.
//
// This function is safe for concurrent access.
func (b *BlockChain) DisconnectStale() (int, error) {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	if b.handoff {
		return 0, errHandoff
	}
	// A header chain with no more work than the best chain says nothing
	// about it.  It isn't kept up by blocks that arrive without their
	// headers first.
	if b.bestHeader.Tip().workSum.Cmp(b.bestChain.Tip().workSum) <= 0 {
		return 0, nil
	}
	stale := list.New()
	for n := b.bestChain.Tip(); n != nil && !b.bestHeader.Contains(n); n = n.parent {
		stale.PushBack(n)
	}
	if stale.Len() == 0 {
		return 0, nil
	}
	if err := b.reorganizeChain(stale, list.New()); err != nil {
		return 0, err
	}

	return stale.Len(), b.index.flushToDB()
}
