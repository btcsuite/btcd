// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"encoding/binary"
	"slices"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// maxChunk is the most blocks a chunk may have. A reference to a coin
	// in memory names its block in eight bits.
	maxChunk = 255

	// maxEvents is the most creates and spends that a block may have. No
	// block of a valid chain comes close.
	maxEvents = 1<<24 - 2

	opSize = chainhash.HashSize + 4
)

// memBlock is what a block does to the coins. It never changes. The events are
// its spends followed by its creates, so where a block spends a coin and creates
// it again, as two blocks of mainnet do, the later event is the one that counts.
type memBlock struct {
	height     int32
	hash, prev chainhash.Hash

	// hashes and offs have the outpoint hash of every event, and where it
	// starts in data.
	hashes []uint64
	offs   []uint32
	spends int

	// data has the outpoint and the Loc of every spend, and the outpoint,
	// the length and the value of every create.
	data []byte
}

func newMemBlock(b *Block, salt coindelta.Salt) *memBlock {
	size := len(b.Spends) * (opSize + locSize)
	for i := range b.Creates {
		size += opSize + 4 + len(b.Creates[i].Value)
	}
	n := len(b.Spends) + len(b.Creates)
	m := &memBlock{
		height: b.Height, hash: b.Hash, prev: b.Prev,
		hashes: make([]uint64, 0, n), offs: make([]uint32, 0, n),
		spends: len(b.Spends), data: make([]byte, 0, size),
	}
	start := func(op *wire.OutPoint) {
		m.hashes = append(m.hashes, salt.Hash(op))
		m.offs = append(m.offs, uint32(len(m.data)))
		m.data = append(m.data, op.Hash[:]...)
		m.data = binary.LittleEndian.AppendUint32(m.data, op.Index)
	}
	for i := range b.Spends {
		s := &b.Spends[i]
		start(&s.Outpoint)
		m.data = binary.LittleEndian.AppendUint64(m.data, s.Loc.run)
		m.data = binary.LittleEndian.AppendUint32(m.data, s.Loc.pos)
	}
	for i := range b.Creates {
		c := &b.Creates[i]
		start(&c.Outpoint)
		m.data = binary.LittleEndian.AppendUint32(
			m.data, uint32(len(c.Value)),
		)
		m.data = append(m.data, c.Value...)
	}

	return m
}

// bytes is about what the block takes in memory, with its share of the index.
func (m *memBlock) bytes() int { return len(m.data) + 40*len(m.hashes) }

func (m *memBlock) isAt(event int, op *wire.OutPoint) bool {
	d := m.data[m.offs[event]:]

	return chainhash.Hash(d[:chainhash.HashSize]) == op.Hash &&
		binary.LittleEndian.Uint32(d[chainhash.HashSize:]) == op.Index
}

func (m *memBlock) outpoint(event int) wire.OutPoint {
	d := m.data[m.offs[event]:]

	return wire.OutPoint{
		Hash:  chainhash.Hash(d[:chainhash.HashSize]),
		Index: binary.LittleEndian.Uint32(d[chainhash.HashSize:]),
	}
}

func (m *memBlock) loc(event int) Loc {
	d := m.data[m.offs[event]+opSize:]

	return Loc{
		run: binary.LittleEndian.Uint64(d),
		pos: binary.LittleEndian.Uint32(d[8:]),
	}
}

func (m *memBlock) value(event int) []byte {
	d := m.data[m.offs[event]+opSize:]
	n := binary.LittleEndian.Uint32(d)

	return d[4 : 4+n : 4+n]
}

// tree is a node of a skew-binary list: a block, and two trees of the same size
// with the blocks before it.
type tree struct {
	block        *memBlock
	newer, older *tree
	size         int
}

func (t *tree) walk(blocks []*memBlock) []*memBlock {
	if t == nil {
		return blocks
	}
	blocks = append(blocks, t.block)

	return t.older.walk(t.newer.walk(blocks))
}

// span is a tree with one hash table over all of its blocks. Only trees that are
// in a list have a table, not those below them, so a list of n blocks has fewer
// than two tables a level.
type span struct {
	tree *tree

	// blocks starts with the newest one.
	blocks []*memBlock

	// slots is an open hash table. A slot has the upper half of the
	// outpoint's hash, the block, and the number of the event plus one.
	slots []uint64
}

func newSpan(t *tree) *span {
	s := &span{tree: t, blocks: t.walk(make([]*memBlock, 0, t.size))}
	n := 0
	for _, b := range s.blocks {
		n += len(b.hashes)
	}
	size := 8
	for size < 2*n {
		size *= 2
	}
	s.slots = make([]uint64, size)
	mask := uint64(size - 1)
	for i, b := range s.blocks {
		for event, h := range b.hashes {
			at := h & mask
			for s.slots[at] != 0 {
				at = (at + 1) & mask
			}
			s.slots[at] = h>>32<<32 | uint64(i)<<24 |
				uint64(event+1)
		}
	}

	return s
}

// find returns the newest event of an outpoint.
func (s *span) find(hash uint64, op *wire.OutPoint) (*memBlock, int) {
	var (
		block *memBlock
		best  = maxChunk + 1
		event int
		mask  = uint64(len(s.slots) - 1)
	)
	for at := hash & mask; s.slots[at] != 0; at = (at + 1) & mask {
		slot := s.slots[at]
		if slot>>32 != hash>>32 {
			continue
		}
		b, e := int(slot>>24&0xff), int(slot&0xffffff)-1
		if b > best || b == best && e < event ||
			!s.blocks[b].isAt(e, op) {

			continue
		}
		block, best, event = s.blocks[b], b, e
	}

	return block, event
}

// spine is a skew-binary random-access list, as described by Okasaki. Adding a
// block and removing the newest one take a constant number of steps, and leave
// the old list as it was. The list of up to 255 blocks has at most eight spans,
// and one of 63 has a single one, so a lookup in it needs few probes.
//
// Adding a block may build the table of all blocks of a span. Over time that is
// one insertion per event and level.
type spine struct {
	head *span
	tail *spine
}

func (s *spine) push(b *memBlock) *spine {
	if s != nil && s.tail != nil &&
		s.head.tree.size == s.tail.head.tree.size {

		t := &tree{b, s.head.tree, s.tail.head.tree,
			2*s.head.tree.size + 1}

		return &spine{newSpan(t), s.tail.tail}
	}

	return &spine{newSpan(&tree{block: b, size: 1}), s}
}

func (s *spine) pop() *spine {
	t := s.head.tree
	if t.size == 1 {
		return s.tail
	}

	return &spine{newSpan(t.newer), &spine{newSpan(t.older), s.tail}}
}

// chunk is a group of consecutive blocks that leave memory together.
type chunk struct {
	spine  *spine
	blocks int
	bytes  int
}

func (c chunk) push(b *memBlock) chunk {
	return chunk{c.spine.push(b), c.blocks + 1, c.bytes + b.bytes()}
}

func (c chunk) pop() chunk {
	return chunk{
		c.spine.pop(), c.blocks - 1,
		c.bytes - c.spine.head.tree.block.bytes(),
	}
}

// all returns the blocks, oldest first.
func (c chunk) all() []*memBlock {
	var blocks []*memBlock
	for s := c.spine; s != nil; s = s.tail {
		blocks = append(blocks, s.head.blocks...)
	}
	slices.Reverse(blocks)

	return blocks
}

// window holds the newest blocks in chunks, oldest first. It is a value: every
// change returns a new window, and a reader may keep the old one.
type window []chunk

func (w window) tip() *memBlock {
	if len(w) == 0 {
		return nil
	}

	return w[len(w)-1].spine.head.tree.block
}

// push adds a block to the last chunk, or to a new one.
func (w window) push(b *memBlock, seal bool) window {
	if seal || len(w) == 0 {
		return append(slices.Clone(w), chunk{}.push(b))
	}
	w = slices.Clone(w)
	w[len(w)-1] = w[len(w)-1].push(b)

	return w
}

func (w window) pop() window {
	w = slices.Clone(w)
	last := len(w) - 1
	if w[last].blocks == 1 {
		return w[:last]
	}
	w[last] = w[last].pop()

	return w
}

// state is what the window knows about an outpoint.
type state uint8

const (
	// untouched means that no block of the window has the outpoint.
	untouched state = iota
	spent
	unspent
)

func (w window) find(hash uint64, op *wire.OutPoint) (state, []byte) {
	for i := len(w) - 1; i >= 0; i-- {
		for s := w[i].spine; s != nil; s = s.tail {
			b, event := s.head.find(hash, op)
			switch {
			case b == nil:

			case event < b.spends:
				return spent, nil

			default:
				return unspent, b.value(event)
			}
		}
	}

	return untouched, nil
}

// net is what a chunk as a whole does. Coins that it creates and spends again
// are gone. Both slices are sorted by shard.
type net struct {
	creates []netCreate
	spends  []Spend
}

type netCreate struct {
	hash  uint64
	op    wire.OutPoint
	value []byte
}

// netOf folds consecutive blocks, oldest first.
func netOf(blocks []*memBlock) net {
	type event struct {
		hash  uint64
		block uint32
		event uint32
	}
	n := 0
	for _, b := range blocks {
		n += len(b.hashes)
	}
	events := make([]event, 0, n)
	for i, b := range blocks {
		for e, h := range b.hashes {
			events = append(events, event{h, uint32(i), uint32(e)})
		}
	}
	slices.SortFunc(events, func(a, b event) int {
		if a.hash != b.hash {
			if a.hash < b.hash {
				return -1
			}
			return 1
		}
		x, y := blocks[a.block].outpoint(int(a.event)),
			blocks[b.block].outpoint(int(b.event))
		if c := compareOutpoints(&x, &y); c != 0 {
			return c
		}
		if a.block != b.block {
			return int(a.block) - int(b.block)
		}
		return int(a.event) - int(b.event)
	})

	var out net
	for i := 0; i < len(events); {
		first, last := events[i], events[i]
		op := blocks[first.block].outpoint(int(first.event))
		for i++; i < len(events) && events[i].hash == first.hash &&
			blocks[events[i].block].isAt(int(events[i].event), &op); i++ {

			last = events[i]
		}

		// A coin from before the chunk is spent first, if at all. One
		// that is there at the end was created last.
		if b := blocks[first.block]; int(first.event) < b.spends {
			out.spends = append(out.spends, Spend{
				Outpoint: op, Loc: b.loc(int(first.event)),
			})
		}
		if b := blocks[last.block]; int(last.event) >= b.spends {
			out.creates = append(out.creates, netCreate{
				first.hash, op, b.value(int(last.event)),
			})
		}
	}

	return out
}
