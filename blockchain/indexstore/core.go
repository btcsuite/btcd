// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import "slices"

// Policy has the constants of the Core.
type Policy struct {
	// ChunkBlocks and ChunkEntries are the numbers of blocks and entries that
	// a chunk of blocks must reach before it goes to disk, and ChunkMax the
	// number of blocks at which it does in any case.
	ChunkBlocks, ChunkEntries, ChunkMax int

	// KeepBlocks is how many blocks must follow a chunk before it goes to
	// disk. A reorganization of fewer blocks changes nothing there.
	KeepBlocks int

	// MaxBlocks and MaxEntries limit what is in memory. At either, Connect
	// waits for the disk.
	MaxBlocks, MaxEntries int

	// Fanout is how many runs of a similar size are merged, and MaxInputs the
	// number of runs that one merge takes at most.
	Fanout, MaxInputs int

	// Merges is the number of merges at the same time.
	Merges int
}

// DefaultPolicy returns the policy for a node that follows the chain.
func DefaultPolicy() Policy {
	return Policy{
		ChunkBlocks: 64, ChunkEntries: 1 << 18, ChunkMax: 1024,
		KeepBlocks: 64, MaxBlocks: 4096, MaxEntries: 1 << 23,
		Fanout: 4, MaxInputs: 64, Merges: 1,
	}
}

// BulkPolicy returns the policy for building the index of a whole chain. It copies
// entries less often, and leaves more runs behind.
func BulkPolicy() Policy {
	p := DefaultPolicy()
	p.Fanout, p.Merges = 16, 2

	return p
}

// RunInfo is what the Core knows about a run.
type RunInfo struct {
	ID uint64

	// From is the height of the first block, and To the one after the last
	// block that counts.
	From, To int32
	Entries  uint64
}

// Event is an input to the Core.
type Event interface{ event() }

// Connected reports that a block with some entries is in memory now.
type Connected struct{ Entries int }

// Disconnected reports that the newest blocks have left memory.
type Disconnected struct{ Blocks int }

// Buried reports that the oldest blocks are on disk and have left memory.
type Buried struct{ Blocks int }

// Drain asks for all blocks to go to disk.
type Drain struct{}

// Changed reports the runs on disk, by height.
type Changed struct{ Runs []RunInfo }

// Merged reports that a merge has ended. It comes after Changed.
type Merged struct{ Runs []uint64 }

func (Connected) event()    {}
func (Disconnected) event() {}
func (Buried) event()       {}
func (Drain) event()        {}
func (Changed) event()      {}
func (Merged) event()       {}

// Effect is something that the Core wants done.
type Effect interface{ effect() }

// BuryEffect asks for the oldest blocks in memory to be written. The outcome comes
// back as a Changed and a Buried event.
type BuryEffect struct{ Blocks int }

// MergeEffect asks for some runs that follow each other to be replaced by one. The
// outcome comes back as a Changed and a Merged event.
type MergeEffect struct{ Runs []uint64 }

func (BuryEffect) effect()  {}
func (MergeEffect) effect() {}

// Core decides when blocks leave memory and which runs are merged. It is a pure
// state machine: it holds no entries, does no I/O and has no clock.
type Core struct {
	policy Policy

	// window has the number of entries of each block in memory.
	window  []int
	entries int

	// burying is the number of the oldest blocks that are being written.
	burying int
	drain   bool

	runs    []RunInfo
	merging map[uint64]bool
	merges  int
}

// NewCore returns a Core for an empty store.
func NewCore(policy Policy) *Core {
	return &Core{policy: policy, merging: make(map[uint64]bool)}
}

// Full returns whether a block has to wait until older ones are on disk.
func (c *Core) Full() bool {
	return len(c.window) >= c.policy.MaxBlocks ||
		c.entries >= c.policy.MaxEntries
}

// Idle returns whether nothing is under way.
func (c *Core) Idle() bool { return c.burying == 0 && c.merges == 0 }

// Loose returns how many of the newest blocks can leave memory at once.
func (c *Core) Loose() int { return len(c.window) - c.burying }

// Step takes an event and returns what to do about it.
func (c *Core) Step(event Event) []Effect {
	switch e := event.(type) {
	case Connected:
		c.window = append(c.window, e.Entries)
		c.entries += e.Entries

		return c.bury()

	case Disconnected:
		at := len(c.window) - e.Blocks
		for _, n := range c.window[at:] {
			c.entries -= n
		}
		c.window = c.window[:at]

	case Drain:
		c.drain = true

		return c.bury()

	case Buried:
		for _, n := range c.window[:e.Blocks] {
			c.entries -= n
		}
		c.window = slices.Clone(c.window[e.Blocks:])
		c.burying = 0

		return c.bury()

	case Changed:
		c.runs = e.Runs

		return c.merge()

	case Merged:
		for _, id := range e.Runs {
			delete(c.merging, id)
		}
		c.merges--

		return c.merge()
	}

	return nil
}

func (c *Core) bury() []Effect {
	if c.burying > 0 {
		return nil
	}
	n := c.chunk()
	if len(c.window) == 0 {
		c.drain = false
	}
	if n == 0 {
		return nil
	}
	c.burying = n

	return []Effect{BuryEffect{n}}
}

// chunk returns how many blocks should go to disk now.
func (c *Core) chunk() int {
	if c.drain {
		return len(c.window)
	}
	free := len(c.window) - c.policy.KeepBlocks
	if c.Full() {
		free = len(c.window)
	}
	entries := 0
	for i := range min(free, c.policy.ChunkMax) {
		entries += c.window[i]
		if i+1 >= c.policy.ChunkBlocks &&
			entries >= c.policy.ChunkEntries {

			return i + 1
		}
	}
	if free >= c.policy.ChunkMax || c.Full() {
		return min(free, c.policy.ChunkMax)
	}

	return 0
}

func (c *Core) merge() []Effect {
	var effects []Effect
	for c.merges < c.policy.Merges {
		ids := planMerge(c.runs, c.merging, c.policy)
		if ids == nil {
			break
		}
		for _, id := range ids {
			c.merging[id] = true
		}
		c.merges++
		effects = append(effects, MergeEffect{ids})
	}

	return effects
}

// planMerge returns the runs to merge, if any. Only neighbors can be merged, since
// the lists of addresses are in the order of the chain. Once enough neighbors are
// of a similar size, with nothing larger between them, they are merged together
// with the smaller ones among them. So an entry is copied about once for each
// power of the fanout.
func planMerge(runs []RunInfo, busy map[uint64]bool, policy Policy) []uint64 {
	top := 0
	for _, r := range runs {
		top = max(top, sizeClass(r.Entries, policy.Fanout))
	}
	for class := 0; class <= top; class++ {
		start, similar := 0, 0
		for i := 0; i <= len(runs); i++ {
			ends := i == len(runs) || busy[runs[i].ID] ||
				sizeClass(runs[i].Entries, policy.Fanout) > class
			gap := !ends && i > start && runs[i-1].To != runs[i].From
			full := i-start == policy.MaxInputs
			if ends || gap || full {
				if similar >= policy.Fanout {
					return idsOf(runs[start:i])
				}
				start, similar = i, 0
				if ends {
					start++
					continue
				}
			}
			if sizeClass(runs[i].Entries, policy.Fanout) == class {
				similar++
			}
		}
	}

	return nil
}

func idsOf(runs []RunInfo) []uint64 {
	ids := make([]uint64, len(runs))
	for i, r := range runs {
		ids[i] = r.ID
	}

	return ids
}

func sizeClass(n uint64, fanout int) int {
	class := 0
	for ; n >= uint64(fanout); n /= uint64(fanout) {
		class++
	}

	return class
}
