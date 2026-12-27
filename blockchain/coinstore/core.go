// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"cmp"
	"slices"
)

// Policy has the constants of the Core.
type Policy struct {
	// ChunkBlocks is the number of blocks from which on a chunk may end.
	// One less than a power of two is best, since such a chunk needs a
	// single hash table.
	ChunkBlocks int

	// ChunkBytes is the size from which on a chunk ends, and ChunkMax the
	// number of blocks at which it ends however small they are.
	ChunkBytes, ChunkMax int

	// KeepBlocks is how many blocks must follow a chunk before it is
	// buried. A reorganization of fewer blocks never touches the disk.
	KeepBlocks int

	// MaxBlocks is the number of blocks in memory at which Connect waits.
	// The caller must have at least as many blocks to go on after a crash.
	MaxBlocks int

	// Fanout is how many runs of a similar size are merged.
	Fanout int

	// MaxDead is the percentage of spent coins at which a run is rewritten.
	MaxDead int

	// MaxSpent is by how many bytes the lists of spent positions may
	// outgrow the bitmaps before these are written in their place.
	MaxSpent int
}

// DefaultPolicy returns the policy that the benchmarks led to.
func DefaultPolicy() Policy {
	return Policy{
		ChunkBlocks: 63, ChunkBytes: 32 << 20, ChunkMax: 127,
		KeepBlocks: 63, MaxBlocks: 255, Fanout: 4, MaxDead: 50,
		MaxSpent: 1 << 20,
	}
}

// RunInfo is what the Core knows about a run.
type RunInfo struct {
	ID          uint64
	Coins, Dead uint32
}

func (r RunInfo) live() uint32 { return r.Coins - r.Dead }

// Event is an input to the Core.
type Event interface{ event() }

// Connected reports that a block is being added.
type Connected struct{ Bytes int }

// Disconnected reports that the newest block is being removed.
type Disconnected struct{ Bytes int }

// Buried reports that the oldest chunk is durable and has left memory.
type Buried struct{}

// Drain asks for all blocks in memory to be buried, however new they are.
type Drain struct{}

// Changed reports the runs of a shard after a commit.
type Changed struct {
	Shard int
	Runs  []RunInfo
}

// Merged reports that the merge of a shard has ended.
type Merged struct{ Shard int }

func (Connected) event()    {}
func (Disconnected) event() {}
func (Buried) event()       {}
func (Drain) event()        {}
func (Changed) event()      {}
func (Merged) event()       {}

// Effect is something that the Core wants done.
type Effect interface{ effect() }

// PushEffect asks for the block of a Connected event to be added in memory.
type PushEffect struct{ NewChunk bool }

// PopEffect asks for the newest block to be removed from memory.
type PopEffect struct{}

// BuryEffect asks for the oldest chunk to be written. The outcome comes back as
// Changed events followed by a Buried event.
type BuryEffect struct{}

// MergeEffect asks for some runs of a shard to be replaced by a single one. The
// outcome comes back as a Changed event followed by a Merged event.
type MergeEffect struct {
	Shard int
	Runs  []uint64
}

func (PushEffect) effect()  {}
func (PopEffect) effect()   {}
func (BuryEffect) effect()  {}
func (MergeEffect) effect() {}

type chunkInfo struct{ blocks, bytes int }

type shardInfo struct {
	runs    []RunInfo
	merging bool
}

// Core decides when blocks leave memory and which runs are merged. It is a pure
// state machine: it holds no coin, does no I/O and has no clock.
//
// Every coin is in exactly one run, and that it is spent is a bit beside the
// run. So runs have no order among them, unlike the tables of a log-structured
// store with delete records, and any set of them may be merged at any time.
type Core struct {
	policy  Policy
	chunks  []chunkInfo
	burying bool

	// drain is the number of chunks to bury without waiting for more.
	drain  int
	shards []shardInfo
}

// NewCore returns a Core for a store without blocks in memory.
func NewCore(policy Policy, shards int) *Core {
	return &Core{policy: policy, shards: make([]shardInfo, shards)}
}

// Blocks returns the number of blocks in memory.
func (c *Core) Blocks() int {
	n := 0
	for _, k := range c.chunks {
		n += k.blocks
	}

	return n
}

// Full returns whether a block has to wait until older ones are buried.
func (c *Core) Full() bool { return c.Blocks() >= c.policy.MaxBlocks }

// CanPop returns whether the newest block is in memory and stays there until it
// is removed.
func (c *Core) CanPop() bool {
	return len(c.chunks) > 1 || len(c.chunks) == 1 && !c.burying
}

// Step takes an event and returns what to do about it, in order.
func (c *Core) Step(event Event) []Effect {
	switch e := event.(type) {
	case Connected:
		fresh := c.newChunk()
		if fresh {
			c.chunks = append(c.chunks, chunkInfo{})
		}
		last := &c.chunks[len(c.chunks)-1]
		last.blocks++
		last.bytes += e.Bytes

		return append([]Effect{PushEffect{fresh}}, c.bury()...)

	case Disconnected:
		last := &c.chunks[len(c.chunks)-1]
		last.blocks--
		last.bytes -= e.Bytes
		if last.blocks == 0 {
			c.chunks = c.chunks[:len(c.chunks)-1]
			c.drain = min(c.drain, len(c.chunks))
		}

		return []Effect{PopEffect{}}

	case Drain:
		c.drain = len(c.chunks)

		return c.bury()

	case Buried:
		c.chunks = slices.Clone(c.chunks[1:])
		c.burying = false
		c.drain = max(c.drain-1, 0)

		return c.bury()

	case Changed:
		c.shards[e.Shard].runs = e.Runs

		return c.merge(e.Shard)

	case Merged:
		c.shards[e.Shard].merging = false

		return c.merge(e.Shard)
	}

	return nil
}

// newChunk returns whether the next block starts a chunk.
func (c *Core) newChunk() bool {
	if len(c.chunks) <= c.drain || len(c.chunks) == 1 && c.burying {
		return true
	}
	last := c.chunks[len(c.chunks)-1]

	return last.blocks >= c.policy.ChunkMax ||
		last.blocks >= c.policy.ChunkBlocks &&
			last.bytes >= c.policy.ChunkBytes
}

func (c *Core) bury() []Effect {
	if c.burying || len(c.chunks) == 0 {
		return nil
	}
	if c.drain == 0 && (len(c.chunks) == 1 ||
		c.Blocks()-c.chunks[0].blocks < c.policy.KeepBlocks) {

		return nil
	}
	c.burying = true

	return []Effect{BuryEffect{}}
}

func (c *Core) merge(shard int) []Effect {
	s := &c.shards[shard]
	if s.merging {
		return nil
	}
	runs := planMerge(s.runs, c.policy)
	if runs == nil {
		return nil
	}
	s.merging = true

	return []Effect{MergeEffect{shard, runs}}
}

// planMerge returns the runs to merge, if any. Runs of a similar size are merged
// once there are enough of them, so a coin is copied about once per size class.
// A run with many spent coins is rewritten to get rid of them. Both take all
// smaller runs along, which costs little and leaves fewer to look at.
func planMerge(runs []RunInfo, policy Policy) []uint64 {
	runs = slices.Clone(runs)
	slices.SortFunc(runs, func(a, b RunInfo) int {
		return cmp.Or(cmp.Compare(a.live(), b.live()),
			cmp.Compare(a.ID, b.ID))
	})
	take := 0
	for i := 0; i < len(runs); {
		class := sizeClass(runs[i].live(), policy.Fanout)
		end := i
		for end < len(runs) &&
			sizeClass(runs[end].live(), policy.Fanout) == class {

			end++
		}
		if end-i >= policy.Fanout {
			take = end
		}
		i = end
	}
	for i, r := range runs {
		if uint64(r.Dead)*100 >= uint64(r.Coins)*uint64(policy.MaxDead) {
			take = max(take, i+1)
		}
	}

	// A merge names the origin of a coin in a byte.
	take = min(take, 255)
	if take == 0 {
		return nil
	}
	ids := make([]uint64, take)
	for i := range ids {
		ids[i] = runs[i].ID
	}

	return ids
}

func sizeClass(n uint32, fanout int) int {
	class := 0
	for ; n >= uint32(fanout); n /= uint32(fanout) {
		class++
	}

	return class
}

// Merging returns whether any merge is under way.
func (c *Core) Merging() bool {
	return slices.ContainsFunc(c.shards, func(s shardInfo) bool {
		return s.merging
	})
}
