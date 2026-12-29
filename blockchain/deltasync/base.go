// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Base has the coins after the block that a pipeline goes on from, see
// Config.Base. They don't change while the pipeline runs. It is safe for
// concurrent use. blockchain.TipCoins is one.
//
// A spend of one of these coins is matched as soon as its block is part of a
// delta, so that the checks of the block don't wait for any other. The spend
// stays in the deltas all the same, where the merges find a second one of the
// same coin. What is left of the spends at the end are exactly those of coins of
// the base, which the caller takes out of its set.
type Base interface {
	// Height and Hash are those of the block.
	Height() int32
	Hash() chainhash.Hash

	// Salt is what the coins are sorted by. The deltas use it too, so that
	// the result can be applied to them shard by shard.
	Salt() coindelta.Salt

	// Fetch looks up coins. It sets found, and the coin if there is one, for
	// each outpoint.
	Fetch(ops []wire.OutPoint, coins []coindelta.Coin, found []bool) error
}

var _ Base = (*blockchain.TipCoins)(nil)

// errNeverCreated is returned for a spend of a coin that neither the base nor a
// block has.
var errNeverCreated = errors.New("spends a coin that was never created")

// baseBatch is the number of coins that are looked up at once.
const baseBatch = 4096

// spendsOfBase calls found for the spends of a delta whose coins the base has,
// and missing for the others, a batch at a time.
func (p *Pipeline) spendsOfBase(d *coindelta.Delta, found coindelta.Matcher,
	missing func(wire.OutPoint, coindelta.Spender) error) error {

	var (
		ops      = make([]wire.OutPoint, 0, baseBatch)
		spenders = make([]coindelta.Spender, 0, baseBatch)
		coins    = make([]coindelta.Coin, baseBatch)
		has      = make([]bool, baseBatch)
		matches  []coindelta.Match
	)
	flush := func() error {
		err := p.cfg.Base.Fetch(ops, coins[:len(ops)], has[:len(ops)])
		if err != nil {
			return err
		}
		matches = matches[:0]
		for i := range ops {
			switch {
			case has[i]:
				matches = append(matches, coindelta.Match{
					Outpoint: ops[i], Coin: coins[i],
					Spender: spenders[i],
				})

			case missing != nil:
				err := missing(ops[i], spenders[i])
				if err != nil {
					return err
				}
			}
		}
		ops, spenders = ops[:0], spenders[:0]
		if found == nil || len(matches) == 0 {
			return nil
		}

		return found(matches)
	}
	err := d.ForEachSpend(func(op wire.OutPoint,
		by coindelta.Spender) error {

		ops, spenders = append(ops, op), append(spenders, by)
		if len(ops) < baseBatch {
			return nil
		}

		return flush()
	})
	if err != nil || len(ops) == 0 {
		return err
	}

	return flush()
}

// matchBase is called with each new delta of blocks.
func (p *Pipeline) matchBase(d *coindelta.Delta) error {
	return p.spendsOfBase(d, p.windows.match, nil)
}

// checkBaseSpends returns an error if an input has no coin, which is one that
// neither a block nor the base has. That shows as a window that isn't complete.
func (p *Pipeline) checkBaseSpends(utxos *coindelta.Delta) error {
	if p.windows.allMatched() {
		return nil
	}
	err := p.spendsOfBase(utxos, nil, func(op wire.OutPoint,
		by coindelta.Spender) error {

		return fmt.Errorf("block at height %d: input %d of "+
			"transaction %d, %v: %w", by.Height, by.Input, by.Tx,
			op, errNeverCreated)
	})
	if err != nil {
		return err
	}

	return errors.New("inputs have no coins, but all spends are of the base")
}

// checkNewCoinBase returns an error if an output of a coinbase is an unspent
// coin of the base already, which is what BIP0030 forbids. The merges can't see
// that, and no other transaction can repeat without a coinbase doing so.
func (p *Pipeline) checkNewCoinBase(height int32, coinBase *btcutil.Tx) error {
	op := wire.OutPoint{Hash: *coinBase.Hash()}
	ops := make([]wire.OutPoint, len(coinBase.MsgTx().TxOut))
	for i := range ops {
		op.Index = uint32(i)
		ops[i] = op
	}
	coins := make([]coindelta.Coin, len(ops))
	found := make([]bool, len(ops))
	if err := p.cfg.Base.Fetch(ops, coins, found); err != nil {
		return err
	}
	for i := range found {
		if found[i] {
			return fmt.Errorf("blocks at heights %d and %d: %w",
				coins[i].Height, height, ErrRepeatedCoinBase)
		}
	}

	return nil
}
