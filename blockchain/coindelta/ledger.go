// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/btcsuite/btcd/btcutil/v2"
)

var (
	// ErrBadValue is returned when an input's amount, or the sum of a
	// transaction's input amounts, is out of range.
	ErrBadValue = errors.New("input value out of range")

	// ErrSpendTooHigh is returned when a transaction spends more than its
	// inputs hold.
	ErrSpendTooHigh = errors.New("transaction spends more than its inputs")

	// ErrBadCoinBaseValue is returned when a coinbase claims more than the
	// subsidy and the fees of its block.
	ErrBadCoinBaseValue = errors.New("coinbase claims too much")

	// ErrImmatureSpend is returned when a coinbase output is spent too
	// soon.
	ErrImmatureSpend = errors.New("coinbase spent before maturity")
)

// Ledger checks the amounts of every block while its inputs are matched in an
// arbitrary order.
//
// The checks only depend on sums over the inputs of a transaction, and on the
// sum of fees over a block. Sums don't care about order, so each match adds
// its coin to its transaction, and the match that brings in the last input of
// a block settles the block.
type Ledger struct {
	from     int32
	blocks   []atomic.Pointer[blockSums]
	settled  atomic.Int64
	maturity int32
	subsidy  func(int32) int64
}

// blockSums are the running sums of a block that still has unmatched inputs.
type blockSums struct {
	// coinBaseOut is the sum of the coinbase's outputs.
	coinBaseOut int64

	// txs holds the sums of every other transaction, in block order.
	txs []txSums

	// left is the number of inputs that have not been matched yet.
	left atomic.Int64
}

type txSums struct {
	in  atomic.Int64
	out int64
}

// NewLedger returns a ledger for the numBlocks blocks starting at height from.
func NewLedger(from int32, numBlocks int, maturity int32,
	subsidy func(height int32) int64) *Ledger {

	return &Ledger{
		from:     from,
		blocks:   make([]atomic.Pointer[blockSums], numBlocks),
		maturity: maturity,
		subsidy:  subsidy,
	}
}

// Settled is the number of blocks whose amounts have been fully checked.
func (l *Ledger) Settled() int64 { return l.settled.Load() }

// AddBlock opens the sums of a block. It must return before a match of one of
// the block's inputs is recorded, so callers add a block before building the
// delta that holds it. The outputs of each transaction must have passed the
// context-free range checks.
func (l *Ledger) AddBlock(height int32, block *btcutil.Block) error {
	msgTxs := block.MsgBlock().Transactions
	sums := &blockSums{txs: make([]txSums, len(msgTxs)-1)}

	var numIn int64
	for i, tx := range msgTxs {
		var out int64
		for _, txOut := range tx.TxOut {
			out += txOut.Value
		}
		if i == 0 {
			sums.coinBaseOut = out
			continue
		}
		sums.txs[i-1].out = out
		numIn += int64(len(tx.TxIn))
	}
	if numIn == 0 {
		return l.settle(height, sums)
	}
	sums.left.Store(numIn)
	l.blocks[height-l.from].Store(sums)

	return nil
}

// Record checks one match, and adds its coin to the spending transaction. Each
// makes a Matcher of it.
func (l *Ledger) Record(m *Match) error {
	height := m.Spender.Height
	if m.Coin.CoinBase && height-m.Coin.Height < l.maturity {
		return fmt.Errorf("block %d tx %d: %w", height, m.Spender.Tx,
			ErrImmatureSpend)
	}
	if m.Coin.Value < 0 || m.Coin.Value > btcutil.MaxSatoshi {
		return fmt.Errorf("block %d tx %d: %w", height, m.Spender.Tx,
			ErrBadValue)
	}

	slot := &l.blocks[height-l.from]
	sums := slot.Load()
	tx := &sums.txs[m.Spender.Tx-1]

	// Every value is at least zero, so the sum passes the limit in this
	// order if and only if it does in the order of the inputs. Checking
	// before the store keeps the sum from ever overflowing.
	for {
		old := tx.in.Load()
		if old+m.Coin.Value > btcutil.MaxSatoshi {
			return fmt.Errorf("block %d tx %d: %w", height,
				m.Spender.Tx, ErrBadValue)
		}
		if tx.in.CompareAndSwap(old, old+m.Coin.Value) {
			break
		}
	}

	if sums.left.Add(-1) != 0 {
		return nil
	}
	slot.Store(nil)

	return l.settle(height, sums)
}

// settle checks a block whose inputs have all been matched.
func (l *Ledger) settle(height int32, sums *blockSums) error {
	allowed := l.subsidy(height)
	for i := range sums.txs {
		tx := &sums.txs[i]
		fee := tx.in.Load() - tx.out
		if fee < 0 {
			return fmt.Errorf("block %d tx %d: %w", height, i+1,
				ErrSpendTooHigh)
		}
		if allowed += fee; allowed < 0 {
			return fmt.Errorf("block %d: fees overflow", height)
		}
	}
	if sums.coinBaseOut > allowed {
		return fmt.Errorf("block %d: %w: %d > %d", height,
			ErrBadCoinBaseValue, sums.coinBaseOut, allowed)
	}
	l.settled.Add(1)

	return nil
}
