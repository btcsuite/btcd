// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"errors"
	"io"
	"slices"
)

// forEach calls f for every unspent coin of a run, in order.
func (r *runRef) forEach(s *Store, f func(*cursor) error) error {
	c := newCursor(r.run, s.salt)
	for {
		if err := c.advance(r.spent); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return err
		}
		if err := f(c); err != nil {
			return err
		}
	}
}

// mergeRuns writes the unspent coins of some runs of a shard into a new one. It
// returns no run if there are none, and otherwise the input that each coin came
// from.
func (s *Store) mergeRuns(shard int, in []runRef) (*run, []uint8, error) {
	n := uint64(0)
	for _, r := range in {
		n += uint64(r.n - r.dead)
	}
	if n == 0 {
		return nil, nil, nil
	}
	if n > maxRunCoins {
		return nil, nil, errors.New("too many coins in a shard")
	}

	type input struct {
		*cursor
		spent bitmap
		id    uint8
	}
	var heads []input
	less := func(a, b *input) bool {
		if a.hash != b.hash {
			return a.hash < b.hash
		}

		return compareOutpoints(&a.op, &b.op) < 0
	}

	// Few runs are merged at a time, so an insertion into a sorted list is
	// as good as a heap.
	insert := func(h input) {
		at := len(heads)
		for at > 0 && less(&heads[at-1], &h) {
			at--
		}
		heads = slices.Insert(heads, at, h)
	}
	for i, r := range in {
		h := input{newCursor(r.run, s.salt), r.spent, uint8(i)}
		if err := h.advance(h.spent); errors.Is(err, io.EOF) {
			continue
		} else if err != nil {
			return nil, nil, err
		}
		insert(h)
	}

	id := s.nextID.Add(1)
	w, err := newSegWriter(s.fs, id)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*run, []uint8, error) {
		w.abort()
		return nil, nil, err
	}
	rw := w.begin(s.nextID.Add(1), shard, uint32(n))
	origin := make([]uint8, 0, n)
	for len(heads) > 0 {
		if len(origin)%4096 == 0 && s.closing.Load() {
			return fail(ErrClosed)
		}
		h := heads[len(heads)-1]
		if err := rw.add(h.hash, &h.op, h.value); err != nil {
			return fail(err)
		}
		origin = append(origin, h.id)
		err := h.advance(h.spent)
		switch {
		case errors.Is(err, io.EOF):
			heads = heads[:len(heads)-1]

		case err != nil:
			return fail(err)

		case len(heads) > 1 && !less(&h, &heads[len(heads)-2]):
			heads = heads[:len(heads)-1]
			insert(h)
		}
	}
	r, err := rw.finish()
	if err != nil {
		return fail(err)
	}
	if err := w.finish(); err != nil {
		return fail(err)
	}
	s.stats.merge.Add(w.off)

	return r, origin, nil
}

// merge replaces some runs of a shard by one. Readers go on with the old runs,
// and blocks are connected and buried while the new one is written.
func (s *Store) merge(e MergeEffect) error {
	snap, err := s.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Release()
	var in []runRef
	for _, r := range snap.base.shards[e.Shard] {
		if slices.Contains(e.Runs, r.id) {
			in = append(in, r)
		}
	}
	out, origin, err := s.mergeRuns(e.Shard, in)
	if err != nil {
		return err
	}
	abort := func(err error) error {
		if out != nil {
			out.file.discard()
		}

		return err
	}

	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if err := s.usableNow(); err != nil {
		return abort(err)
	}
	old := s.base
	next := &base{
		height: old.height, hash: old.hash,
		shards: slices.Clone(old.shards),
	}
	next.shards[e.Shard] = nil
	for _, r := range old.shards[e.Shard] {
		if !slices.Contains(e.Runs, r.id) {
			next.shards[e.Shard] = append(next.shards[e.Shard], r)
		}
	}
	var records []spentRecord
	if out != nil {
		before, now := make([]bitmap, len(in)), make([]bitmap, len(in))
		for i, r := range in {
			before[i], now[i] = r.spent, old.find(r.id).spent
		}
		ref := runRef{run: out, spent: newBitmap(out.n)}
		if late := carry(origin, before, now); len(late) > 0 {
			for _, pos := range late {
				ref.spent.set(pos)
			}
			ref.dead = uint32(len(late))
			records = []spentRecord{{run: out.id, positions: late}}
		}
		next.shards[e.Shard] = append(next.shards[e.Shard], ref)
	}
	if err := s.commit(next, records); err != nil {
		return err
	}
	s.stats.merges.Add(1)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.install(next)
	s.step(Changed{e.Shard, runInfos(next.shards[e.Shard])})
	s.step(Merged{e.Shard})

	return nil
}
