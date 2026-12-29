// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
)

// ErrRepeatedCoinBase is returned for a chain in which two coinbases have the
// same transaction ID. The merges can't tell whether the outputs of the first
// one were all spent before the second, so such a chain has to be validated in
// order.
var ErrRepeatedCoinBase = errors.New("coinbase repeats an earlier one")

// coinBases checks that no two coinbases have the same transaction ID, for
// blocks in any order. The merges depend on this.
//
// From the BIP0034 height on, every coinbase starts with the height of its
// block, so two of these always differ. Before, miners could write anything
// there, including the height of a much later block, and then a copy is valid at
// that height. So two things are left to check: the early coinbases against each
// other, and each of them against the one block whose height it starts with.
//
// Bitcoin Core and btcd hard-code the result of the second check for mainnet,
// and look up every output again from height 1,983,702 on, which is the lowest
// height that matters. Here the check costs one block read for each early
// coinbase that starts with a height between BIP0034 and the tip. On mainnet
// there is only one so far, for height 490,897.
type coinBases struct {
	// tip is the last height, and bip34 the first one at which coinbases
	// have to start with the height.
	tip, bip34 int32

	// skipped holds the heights whose coinbase was overwritten.
	skipped []int32

	// from is the height of the first block that will be added.
	from int32

	// early holds the IDs of the coinbases below bip34, by height. Each
	// block writes its own entry only.
	early []chainhash.Hash

	mu     sync.Mutex
	claims []claim
}

// claim is an early coinbase that starts with the height of a later block. That
// block may be above the tip.
type claim struct{ height, claimed int32 }

// earlyCoinBase is what is kept of the coinbase at a height below BIP0034.
// Claimed is zero if it makes no claim.
type earlyCoinBase struct {
	Height, Claimed int32
	ID              chainhash.Hash
}

func newCoinBases(tip, bip34 int32, skipped []int32) *coinBases {
	return &coinBases{
		tip: tip, bip34: bip34, skipped: skipped, from: 1,
		early: make([]chainhash.Hash, max(0, min(tip+1, bip34))),
	}
}

// add takes the coinbase of a block that has passed the checks that don't need
// coins. It is safe for concurrent use with different heights.
func (c *coinBases) add(height int32, coinBase *btcutil.Tx) {
	// An overwritten coinbase has no outputs in any delta, so it may repeat.
	if height >= c.bip34 || slices.Contains(c.skipped, height) {
		return
	}
	c.early[height] = *coinBase.Hash()

	// This is the function that decides whether a coinbase is valid at the
	// height of the later block, so an error means that it never is.
	claimed, err := blockchain.ExtractCoinbaseHeight(coinBase)
	if err != nil || claimed < c.bip34 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claims = append(c.claims, claim{height, claimed})
}

// save returns what is known of the blocks for which added returns true. These
// must have been added.
func (c *coinBases) save(added func(int32) bool) []earlyCoinBase {
	c.mu.Lock()
	defer c.mu.Unlock()

	claimed := make(map[int32]int32, len(c.claims))
	for _, claim := range c.claims {
		claimed[claim.height] = claim.claimed
	}
	var saved []earlyCoinBase
	for i := range c.early {
		h := int32(i)
		if h > 0 && added(h) && !slices.Contains(c.skipped, h) {
			saved = append(saved, earlyCoinBase{
				h, claimed[h], c.early[h],
			})
		}
	}

	return saved
}

// restore adds what save has returned.
func (c *coinBases) restore(saved []earlyCoinBase) error {
	for _, s := range saved {
		if s.Height < 1 || int(s.Height) >= len(c.early) {
			return fmt.Errorf("%w: early coinbase at height %d",
				ErrCorrupt, s.Height)
		}
		c.early[s.Height] = s.ID
		if s.Claimed > 0 {
			c.claims = append(c.claims, claim{s.Height, s.Claimed})
		}
	}

	return nil
}

// check returns an error if a coinbase repeats. All blocks after the genesis
// block must have been added. The function late returns the ID of the coinbase
// at a height from bip34 on.
func (c *coinBases) check(late func(int32) (chainhash.Hash, error)) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// The genesis block has no outputs that could be overwritten.
	heights := make([]int32, 0, len(c.early))
	for h := c.from; int(h) < len(c.early); h++ {
		if !slices.Contains(c.skipped, h) {
			heights = append(heights, h)
		}
	}
	slices.SortStableFunc(heights, func(a, b int32) int {
		return bytes.Compare(c.early[a][:], c.early[b][:])
	})
	for i := 1; i < len(heights); i++ {
		first, again := heights[i-1], heights[i]
		if c.early[first] == c.early[again] {
			return repeated(first, again)
		}
	}

	return c.compare(late)
}

// settle does the part of check for later blocks for which done returns true, so
// that they are not needed any more. If the early block is unknown yet, it comes up
// again.
func (c *coinBases) settle(done func(int32) bool,
	late func(int32) (chainhash.Hash, error)) error {

	c.mu.Lock()
	defer c.mu.Unlock()

	var open []claim
	all := c.claims
	for _, claim := range all {
		if !done(claim.claimed) {
			open = append(open, claim)
			continue
		}
		c.claims = append(c.claims[:0:0], claim)
		if err := c.compare(late); err != nil {
			return err
		}
	}
	c.claims = open

	return nil
}

// compare compares the early coinbases that make a claim with the ones at these
// heights.
func (c *coinBases) compare(late func(int32) (chainhash.Hash, error)) error {
	for _, claim := range c.claims {
		if claim.claimed > c.tip {
			continue
		}
		id, err := late(claim.claimed)
		if err != nil {
			return err
		}
		if id == c.early[claim.height] {
			return repeated(claim.height, claim.claimed)
		}
	}

	return nil
}

func repeated(first, again int32) error {
	return fmt.Errorf("blocks at heights %d and %d: %w", first, again,
		ErrRepeatedCoinBase)
}
