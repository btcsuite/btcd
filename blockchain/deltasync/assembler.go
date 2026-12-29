// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

// leaf is a range of heights, From included and To excluded, whose blocks
// become one delta.
type leaf struct{ from, to int32 }

// assembler groups blocks that arrive in any order into leaves of consecutive
// heights which are heavy enough to be worth a delta. It is a pure value and
// holds no blocks.
type assembler struct {
	// target is the weight at which a leaf is done.
	target int

	// from and to bound the chain.
	from, to int32

	// weights holds the weight of each run that is still open, by its first
	// height, and starts the first height of a run by its end.
	runs   map[int32]run
	starts map[int32]int32

	// closed marks heights which are part of a finished leaf.
	closed map[int32]struct{}
}

// skip marks a leaf that is finished already. It must be called before the
// neighboring blocks are added.
func (a *assembler) skip(l leaf) {
	a.closed[l.from] = struct{}{}
	a.closed[l.to-1] = struct{}{}
}

type run struct {
	to     int32
	weight int
}

func newAssembler(from, to int32, target int) *assembler {
	return &assembler{
		target: target, from: from, to: to,
		runs:   make(map[int32]run),
		starts: make(map[int32]int32),
		closed: make(map[int32]struct{}),
	}
}

// add takes a block, which must be new, and returns the leaves it completes.
func (a *assembler) add(height int32, weight int) []leaf {
	from, r := height, run{height + 1, weight}
	if start, ok := a.starts[height]; ok {
		left := a.runs[start]
		a.remove(start)
		from, r.weight = start, r.weight+left.weight
	}
	if right, ok := a.runs[height+1]; ok {
		a.remove(height + 1)
		r.to, r.weight = right.to, r.weight+right.weight
	}
	a.runs[from] = r
	a.starts[r.to] = from

	if r.weight < a.target && !a.boxed(from, r.to) {
		return nil
	}

	// Closing this run may box in the ones next to it.
	leaves := []leaf{a.close(from)}
	if start, ok := a.starts[from]; ok && a.boxed(start, from) {
		leaves = append(leaves, a.close(start))
	}
	if right, ok := a.runs[r.to]; ok && a.boxed(r.to, right.to) {
		leaves = append(leaves, a.close(r.to))
	}

	return leaves
}

// flush closes every open run.
func (a *assembler) flush() []leaf {
	leaves := make([]leaf, 0, len(a.runs))
	for from := range a.runs {
		leaves = append(leaves, a.close(from))
	}

	return leaves
}

// boxed returns whether a run can't grow any more.
func (a *assembler) boxed(from, to int32) bool {
	_, left := a.closed[from-1]
	_, right := a.closed[to]

	return (from == a.from || left) && (to == a.to || right)
}

func (a *assembler) close(from int32) leaf {
	r := a.runs[from]
	a.remove(from)

	// Only the ends of a leaf are ever looked up.
	a.closed[from] = struct{}{}
	a.closed[r.to-1] = struct{}{}

	return leaf{from, r.to}
}

func (a *assembler) remove(from int32) {
	delete(a.starts, a.runs[from].to)
	delete(a.runs, from)
}
