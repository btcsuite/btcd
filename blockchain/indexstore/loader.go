// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/chainhash/v2"
)

const (
	// spanBytes is the size from which on consecutive blocks become a run.
	spanBytes = 32 << 20

	// DefaultPending is the size of all waiting blocks above which the largest
	// span is written, even if it is small.
	DefaultPending = 256 << 20
)

// span is a sequence of consecutive blocks.
type span struct {
	blocks []*Prepared
	size   int
}

// spans collects blocks that come in any order. It is a pure data structure.
type spans struct {
	// byFrom and byTo have the same spans, by the height of the first block
	// and by the one after the last block.
	byFrom, byTo map[int32]*span
	size         int
}

func newSpans() *spans {
	return &spans{byFrom: map[int32]*span{}, byTo: map[int32]*span{}}
}

func (s *spans) remove(p *span) {
	from := p.blocks[0].Height
	delete(s.byFrom, from)
	delete(s.byTo, from+int32(len(p.blocks)))
	s.size -= p.size
}

func (s *spans) insert(p *span) {
	from := p.blocks[0].Height
	s.byFrom[from] = p
	s.byTo[from+int32(len(p.blocks))] = p
	s.size += p.size
}

// add adds a block that isn't there yet. It returns a span to write, which has
// been removed, or nil.
func (s *spans) add(b *Prepared, spanSize, maxSize int) *span {
	p := &span{[]*Prepared{b}, b.Size()}
	if before := s.byTo[b.Height]; before != nil {
		s.remove(before)
		p.blocks = append(before.blocks, b)
		p.size += before.size
	}
	if after := s.byFrom[b.Height+1]; after != nil {
		s.remove(after)
		p.blocks = append(p.blocks, after.blocks...)
		p.size += after.size
	}
	s.insert(p)
	if p.size < spanSize {
		if s.size <= maxSize {
			return nil
		}
		for _, q := range s.byFrom {
			if q.size > p.size {
				p = q
			}
		}
	}
	s.remove(p)

	return p
}

// take removes any span and returns it, or nil if there is none.
func (s *spans) take() *span {
	for _, p := range s.byFrom {
		s.remove(p)
		return p
	}

	return nil
}

// Loader fills a store that was opened with Bulk, with blocks in any order. Its
// methods are safe for concurrent use.
type Loader struct {
	store             *Store
	spanSize, maxSize int

	mu    sync.Mutex
	idle  *sync.Cond
	spans *spans
	// known has the hash of every block that was added or was there before.
	known map[int32]chainhash.Hash

	// writes is the number of spans being written, and writing their size.
	writes, writing int
	err             error
}

// NewLoader returns a loader that goes on with what a store has. Up to pending bytes
// of blocks wait in memory, and half as much more is being written.
func NewLoader(s *Store, pending int) (*Loader, error) {
	l := &Loader{
		store: s, spanSize: min(spanBytes, pending/4), maxSize: pending,
		spans: newSpans(), known: make(map[int32]chainhash.Hash),
	}
	l.idle = sync.NewCond(&l.mu)
	err := s.EachHash(func(height int32, hash chainhash.Hash) bool {
		l.known[height] = hash
		return true
	})

	return l, err
}

// Hash returns the block that was added at a height, and whether there is one.
func (l *Loader) Hash(height int32) (chainhash.Hash, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	hash, ok := l.known[height]

	return hash, ok
}

// Add adds a block. It may write this and other blocks before it returns. A block
// that is there already is left out. Another block at the same height is an error.
func (l *Loader) Add(b *Prepared) error {
	l.mu.Lock()
	for l.err == nil && l.writing > l.maxSize/2 {
		l.idle.Wait()
	}
	if l.err != nil {
		defer l.mu.Unlock()
		return l.err
	}
	if h, ok := l.known[b.Height]; ok {
		l.mu.Unlock()
		if h != b.Hash {
			return fmt.Errorf("%w: another block at height %d",
				ErrOrder, b.Height)
		}

		return nil
	}
	l.known[b.Height] = b.Hash
	p := l.spans.add(b, l.spanSize, l.maxSize)
	if p == nil {
		l.mu.Unlock()
		return nil
	}
	l.writes++
	l.writing += p.size
	l.mu.Unlock()

	return l.write(p)
}

// write writes a span that the caller has counted in writes.
func (l *Loader) write(p *span) error {
	err := l.store.AddBlocks(p.blocks)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil && l.err == nil {
		l.err = err
	}
	l.writes--
	l.writing -= p.size
	l.idle.Broadcast()

	return err
}

// Sync makes all blocks durable whose Add has returned.
func (l *Loader) Sync() error {
	l.mu.Lock()
	for l.err == nil {
		p := l.spans.take()
		if p == nil {
			break
		}
		l.writes++
		l.writing += p.size
		l.mu.Unlock()
		if err := l.write(p); err != nil {
			return err
		}
		l.mu.Lock()
	}
	defer l.mu.Unlock()
	for l.err == nil && l.writes > 0 {
		l.idle.Wait()
	}

	return l.err
}
