// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"cmp"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// runRef is a run with what is known about its coins at some height.
type runRef struct {
	*run
	spent bitmap
	dead  uint32
}

// base is the set of coins on disk. It never changes; a commit makes a new one.
type base struct {
	height int32
	hash   chainhash.Hash

	// shards has the runs of every shard, newest first.
	shards [][]runRef

	// refs counts the store itself and every reader.
	refs atomic.Int64
}

func (b *base) each(f func(*runRef)) {
	for _, runs := range b.shards {
		for i := range runs {
			f(&runs[i])
		}
	}
}

// acquire is called while the store refers to the base.
func (b *base) acquire() *base {
	b.refs.Add(1)

	return b
}

func (b *base) release() {
	if b.refs.Add(-1) == 0 {
		b.each(func(r *runRef) { r.file.release() })
	}
}

// find returns the run with an ID.
func (b *base) find(id uint64) *runRef {
	for _, runs := range b.shards {
		for i := range runs {
			if runs[i].id == id {
				return &runs[i]
			}
		}
	}

	return nil
}

// Snapshot is the set of coins after some block. It stays the same while the
// store goes on. Release must be called at the end, because files that the store
// no longer needs are kept until then.
type Snapshot struct {
	store  *Store
	window window
	base   *base
	once   sync.Once
}

// Release ends the use of the snapshot.
func (s *Snapshot) Release() { s.once.Do(s.base.release) }

// Tip returns the block that the snapshot was taken after.
func (s *Snapshot) Tip() (int32, chainhash.Hash) {
	if tip := s.window.tip(); tip != nil {
		return tip.height, tip.hash
	}

	return s.base.height, s.base.hash
}

// probe is a coin that may be the one that a lookup wants.
type probe struct {
	run         *run
	page, pages uint32
	pos         uint32
	want        int
}

// Fetch looks up many coins at once. It sets the element of coins that belongs to
// each outpoint. Coins that are spent or never existed are not found, and almost
// never cause a read. For the others, the pages that hold them are read by
// several goroutines, each page once.
func (s *Snapshot) Fetch(ops []wire.OutPoint, coins []Coin) error {
	probes := make([]probe, 0, len(ops)+len(ops)/8+1)
	for i := range ops {
		coins[i] = Coin{}
		hash := s.store.salt.Hash(&ops[i])
		state, value := s.window.find(hash, &ops[i])
		switch state {
		case spent:
			continue

		case unspent:
			coins[i] = Coin{Found: true, Value: value}
			continue
		}
		runs := s.base.shards[shardOf(hash)]
		for r := range runs {
			from, to := runs[r].idx.find(hash)
			for pos := from; pos < to; pos++ {
				if runs[r].spent.has(pos) {
					continue
				}
				page, pages := runs[r].page(pos)
				probes = append(probes, probe{
					runs[r].run, page, pages, pos, i,
				})
			}
		}
	}

	return s.read(probes, ops, coins)
}

func (s *Snapshot) read(probes []probe, ops []wire.OutPoint,
	coins []Coin) error {

	if len(probes) == 0 {
		return nil
	}
	if len(probes) == 1 {
		return readGroup(probes, ops, coins)
	}
	slices.SortFunc(probes, func(a, b probe) int {
		return cmp.Or(cmp.Compare(a.run.id, b.run.id),
			cmp.Compare(a.pos, b.pos))
	})

	// starts has the first probe of every page.
	starts := make([]int, 0, len(probes)+1)
	for i := range probes {
		if i == 0 || probes[i].run != probes[i-1].run ||
			probes[i].page != probes[i-1].page {

			starts = append(starts, i)
		}
	}
	groups := len(starts)
	starts = append(starts, len(probes))

	var (
		next atomic.Int64
		wg   sync.WaitGroup
		fail atomic.Pointer[error]
	)
	work := func() {
		for {
			i := int(next.Add(1)) - 1
			if i >= groups || fail.Load() != nil {
				return
			}
			err := readGroup(
				probes[starts[i]:starts[i+1]], ops, coins,
			)
			if err != nil {
				fail.Store(&err)
			}
		}
	}
	for range min(s.store.opts.Readers, groups) - 1 {
		wg.Go(work)
	}
	work()
	wg.Wait()
	if err := fail.Load(); err != nil {
		return *err
	}

	return nil
}

var pagePool = sync.Pool{New: func() any {
	b := make([]byte, pageSize)
	return &b
}}

// readGroup reads one page and takes the coins of all its probes from it.
// Different probes never belong to the same coin, but may have the same want. At
// most one of these is the coin.
func readGroup(probes []probe, ops []wire.OutPoint, coins []Coin) error {
	p := &probes[0]
	var buf []byte
	if p.pages == 1 {
		pooled := pagePool.Get().(*[]byte)
		defer pagePool.Put(pooled)
		buf = *pooled
	} else {
		buf = make([]byte, int(p.pages)*pageSize)
	}
	at := p.run.first[p.page]
	rest, count, err := p.run.readPage(buf, p.page, at)
	if err != nil {
		return err
	}
	end := at + uint32(count)

	// Several probes may look at the same position, because outpoints that
	// have the same tag do.
	var (
		op    wire.OutPoint
		value []byte
	)
	for i := range probes {
		p := &probes[i]
		if p.pos >= end {
			return fmt.Errorf("%s: page %d: %w", p.run.file.name,
				p.page, ErrCorrupt)
		}
		for ; at <= p.pos; at++ {
			value, rest, err = nextCoin(rest, &op)
			if err != nil {
				return fmt.Errorf("%s: page %d: %w",
					p.run.file.name, p.page, err)
			}
		}
		if op == ops[p.want] {
			coins[p.want] = Coin{
				Found: true, Value: slices.Clone(value),
				Loc: Loc{p.run.id, p.pos},
			}
		}
	}

	return nil
}

// ForEach calls f for every coin, in no particular order and from one goroutine
// per shard. The value is only borrowed.
func (s *Snapshot) ForEach(f func(op *wire.OutPoint, value []byte) error) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		fail error
	)
	var blocks []*memBlock
	for _, c := range s.window {
		blocks = append(blocks, c.all()...)
	}
	recent := netOf(blocks)
	gone := make(map[wire.OutPoint]bool, len(recent.spends))
	for i := range recent.spends {
		gone[recent.spends[i].Outpoint] = true
	}
	limit := make(chan struct{}, s.store.opts.Workers)
	run := func(task func() error) {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			if err := task(); err != nil {
				mu.Lock()
				fail = cmp.Or(fail, err)
				mu.Unlock()
			}
		})
	}
	run(func() error {
		for i := range recent.creates {
			c := &recent.creates[i]
			if err := f(&c.op, c.value); err != nil {
				return err
			}
		}

		return nil
	})
	s.base.each(func(r *runRef) {
		run(func() error {
			return r.forEach(s.store, func(c *cursor) error {
				if gone[c.op] {
					return nil
				}

				return f(&c.op, c.value)
			})
		})
	})
	wg.Wait()

	return fail
}
