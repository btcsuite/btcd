// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// applyBatch is the number of spends that Apply looks up at once.
const applyBatch = 1 << 16

// ErrShard is returned by Apply for a coin of another shard than the one that
// was asked for, or for one that comes twice.
var ErrShard = errors.New("coin is in the wrong shard or repeated")

// Salt returns the salt that the store sorts its coins by.
func (s *Store) Salt() coindelta.Salt { return s.salt }

// Apply moves the store from its tip to a later block of the same chain in one
// step, for a caller that has worked out what all the blocks in between do to
// the coins together. It calls changes once for every shard, in order, for the
// coins of that shard which are spent and created: a coin that is created and
// spent in between is in neither. The spends must be of coins that the store
// has, and the creates of coins that it doesn't have, unless they are spent too.
// The values are only read.
//
// Either all of it happens or nothing. The blocks don't stay in memory, so
// disconnecting one of them later takes Undo.
//
// The caller must have the blocks on disk in a way that survives a crash, as
// for Options.BeforeBury, and must not call other methods that change the store
// until Apply returns.
func (s *Store) Apply(height int32, hash chainhash.Hash,
	changes func(shard int) ([]wire.OutPoint, []Create, error)) error {

	// The blocks in memory come first.
	if err := s.Flush(); err != nil {
		return err
	}
	if tip, _ := s.Tip(); height <= tip {
		return fmt.Errorf("%w: %d is not after %d", ErrOrder, height,
			tip)
	}
	if s.opts.BeforeBury != nil {
		if err := s.opts.BeforeBury(); err != nil {
			return err
		}
	}
	snap, err := s.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Release()

	var (
		w       *segWriter
		created []*run
		spends  []Spend
	)
	abort := func(err error) error {
		if w != nil {
			w.abort()
		}

		return err
	}
	for shard := range numShards {
		spent, creates, err := changes(shard)
		if err != nil {
			return abort(err)
		}
		found, err := s.locateShard(snap, shard, spent)
		if err != nil {
			return abort(err)
		}
		spends = append(spends, found...)
		if len(creates) == 0 {
			continue
		}
		sorted, err := s.sortShard(shard, creates)
		if err != nil {
			return abort(err)
		}
		if w == nil {
			w, err = newSegWriter(s.fs, s.nextID.Add(1))
			if err != nil {
				return err
			}
		}
		rw := w.begin(s.nextID.Add(1), shard, uint32(len(sorted)))
		for i := range sorted {
			c := &sorted[i]
			if err := rw.add(c.hash, &c.op, c.value); err != nil {
				return abort(err)
			}
		}
		r, err := rw.finish()
		if err != nil {
			return abort(err)
		}
		created = append(created, r)
	}
	if w != nil {
		if err := w.finish(); err != nil {
			return abort(err)
		}
		s.stats.bury.Add(w.off)
	}

	return s.swap(created, spends, height, hash, nil)
}

// locateShard looks up the coins that are spent in a shard.
func (s *Store) locateShard(snap *Snapshot, shard int,
	ops []wire.OutPoint) ([]Spend, error) {

	sorted := slices.Clone(ops)
	slices.SortFunc(sorted, func(a, b wire.OutPoint) int {
		return compareOutpoints(&a, &b)
	})
	for i := range sorted {
		if shardOf(s.salt.Hash(&sorted[i])) != shard ||
			i > 0 && sorted[i] == sorted[i-1] {

			return nil, fmt.Errorf("%w: %v", ErrShard, sorted[i])
		}
	}
	spends := make([]Spend, 0, len(ops))
	coins := make([]Coin, applyBatch)
	for batch := range slices.Chunk(sorted, applyBatch) {
		found := coins[:len(batch)]
		clear(found)
		if err := snap.Fetch(batch, found); err != nil {
			return nil, err
		}
		for i := range batch {
			if !found[i].Found {
				return nil, fmt.Errorf("%w: %v", ErrMissingCoin,
					batch[i])
			}
			spends = append(spends, Spend{batch[i], found[i].Loc})
		}
	}

	return spends, nil
}

// sortShard puts the coins of a shard in the order of a run.
func (s *Store) sortShard(shard int, creates []Create) ([]netCreate, error) {
	sorted := make([]netCreate, len(creates))
	for i := range creates {
		c := &creates[i]
		sorted[i] = netCreate{s.salt.Hash(&c.Outpoint), c.Outpoint,
			c.Value}
		if shardOf(sorted[i].hash) != shard {
			return nil, fmt.Errorf("%w: %v", ErrShard, c.Outpoint)
		}
	}
	slices.SortFunc(sorted, func(a, b netCreate) int {
		return cmp.Or(cmp.Compare(a.hash, b.hash),
			compareOutpoints(&a.op, &b.op))
	})
	for i := 1; i < len(sorted); i++ {
		if sorted[i].op == sorted[i-1].op {
			return nil, fmt.Errorf("%w: %v", ErrShard, sorted[i].op)
		}
	}

	return sorted, nil
}
