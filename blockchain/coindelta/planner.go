// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"fmt"
	"slices"
)

// Range is a run of consecutive blocks, from From up to but not including To.
type Range struct {
	From, To int32
}

// PlanEvent is an input to the Planner.
type PlanEvent interface{ planEvent() }

// Ready reports that the delta of a range exists, whether it was built from
// blocks or merged from two others.
type Ready struct {
	Range Range

	// Weight is the number of entries in the delta, which is what merging
	// it costs.
	Weight int
}

// Seal reports that every range below To has been handed out for building, so
// that waiting for more neighbors no longer saves any work.
type Seal struct {
	To int32
}

// Resolved reports that a ResolveEffect is done.
type Resolved struct {
	Range Range
}

// Idle reports whether the checks have run out of blocks whose coins are all known,
// so that cores are free to find more of them. Then the ResolveRatio doesn't matter,
// so the sender has to bound the reads.
type Idle struct {
	Now bool
}

func (Ready) planEvent()    {}
func (Idle) planEvent()     {}
func (Seal) planEvent()     {}
func (Resolved) planEvent() {}

// PlanEffect is something the Planner wants done.
type PlanEffect interface{ planEffect() }

// MergeEffect asks for the deltas of two adjacent ranges to be merged. The
// outcome comes back as a Ready event for the range that covers both.
type MergeEffect struct {
	Left, Right Range

	// Quiet is whether the matches of the merge were already reported by a
	// ResolveEffect, and must not be reported again.
	Quiet bool
}

// ResolveEffect asks for all unresolved spends of a range to be matched with
// the coins of the ranges in Prefix, which together cover everything below it.
// No delta changes. A Resolved event reports the end.
type ResolveEffect struct {
	Range  Range
	Prefix []Range
}

func (MergeEffect) planEffect()   {}
func (ResolveEffect) planEffect() {}

// planned is a range the planner knows a delta for.
type planned struct {
	Range
	weight int

	// busy is whether the range is an operand of a merge in flight, or is
	// being resolved.
	busy bool

	// resolving is whether a ResolveEffect was issued for the range, and
	// resolved whether every match of its spends has been reported. A range
	// that starts at the first block has no earlier coins to wait for.
	resolving, resolved bool
}

// Planner decides which deltas to merge, and when. It is a pure state machine:
// it holds no delta and starts nothing itself.
//
// An entry is copied by every merge it is part of, so the planner merges
// ranges of similar weight, as a log-structured store does. Adjacent ranges
// that differ by more than a factor of two are left alone until one of them has
// grown, unless the lighter one has heavier neighbors on both sides and can't
// grow on its own.
//
// Merging alone would report the matches between two heavy ranges late: at the
// end of the chain, the last half of the blocks still waits for coins of the
// first half. So once all blocks below a range are there, and the range is not
// too light compared to them, its spends are resolved by reading the ranges
// below it. That copies nothing. While the checks are idle, lighter ranges are resolved
// too, one at a time. The resolved ranges always form a prefix of the
// chain, and a range is only merged with one in the same state, or into the range
// that starts at the first block.
type Planner struct {
	// ResolveRatio is how many times heavier than a range everything below
	// it may be for the range to be resolved early. It bounds how often an
	// entry is read for this purpose. If it is zero, spends are only
	// resolved by merges.
	ResolveRatio int

	// First is the height that the ranges start at. It is above zero if the
	// coins of the blocks below it are known to the caller already, which
	// then matches their spends itself. It must be set before the first
	// Step.
	First int32

	// idle is what the last Idle event said.
	idle bool

	// ranges is sorted and has no overlaps.
	ranges []planned
	sealed int32
}

// NewPlanner returns a planner that knows of no ranges.
func NewPlanner() *Planner { return &Planner{sealed: -1} }

// Done returns whether a single range covers every block below the seal.
func (p *Planner) Done() bool {
	return p.sealed >= 0 && len(p.ranges) == 1 && !p.ranges[0].busy &&
		p.ranges[0].From == p.First && p.ranges[0].To == p.sealed
}

// Ranges returns the ranges the planner knows, in order.
func (p *Planner) Ranges() []Range {
	ranges := make([]Range, len(p.ranges))
	for i := range p.ranges {
		ranges[i] = p.ranges[i].Range
	}

	return ranges
}

// Step applies an event and returns the work to start, the most urgent first.
// An error means that the event contradicts what came before.
func (p *Planner) Step(event PlanEvent) ([]PlanEffect, error) {
	switch e := event.(type) {
	case Ready:
		if err := p.ready(e); err != nil {
			return nil, err
		}

	case Seal:
		if n := len(p.ranges); n > 0 && p.ranges[n-1].To > e.To {
			return nil, fmt.Errorf("seal at %d is below range %v",
				e.To, p.ranges[n-1].Range)
		}
		p.sealed = e.To

	case Idle:
		p.idle = e.Now

	case Resolved:
		i := slices.IndexFunc(p.ranges, func(o planned) bool {
			return o.Range == e.Range && o.resolving
		})
		if i < 0 {
			return nil, fmt.Errorf("range %v isn't being resolved",
				e.Range)
		}
		r := &p.ranges[i]
		r.busy, r.resolving, r.resolved = false, false, true

	default:
		return nil, fmt.Errorf("unknown event %T", event)
	}

	return p.plan(), nil
}

// ready adds a range. It replaces the two operands if it is a finished merge.
func (p *Planner) ready(e Ready) error {
	r := e.Range
	if r.From < p.First || r.From >= r.To || p.sealed >= 0 && r.To > p.sealed {
		return fmt.Errorf("range %v is out of bounds", r)
	}

	i := slices.IndexFunc(p.ranges, func(o planned) bool {
		return o.To > r.From
	})
	if i < 0 {
		i = len(p.ranges)
	}
	next := planned{
		Range: r, weight: e.Weight, resolved: r.From == p.First,
	}

	overlap := i
	for overlap < len(p.ranges) && p.ranges[overlap].From < r.To {
		overlap++
	}
	switch overlap - i {
	case 0:
		p.ranges = slices.Insert(p.ranges, i, next)
		return nil

	case 2:
		left, right := p.ranges[i], p.ranges[i+1]
		if left.busy && right.busy && !left.resolving &&
			!right.resolving && left.From == r.From &&
			left.To == right.From && right.To == r.To {

			next.resolved = left.resolved
			p.ranges = slices.Replace(p.ranges, i, i+2, next)
			return nil
		}
	}

	return fmt.Errorf("range %v overlaps one that isn't its operand", r)
}

// plan marks and returns everything that is worth starting.
func (p *Planner) plan() []PlanEffect {
	effects := p.resolve()

	type pair struct{ index, weight int }
	var pairs []pair
	for i := range len(p.ranges) - 1 {
		if p.worthMerging(i) {
			pairs = append(pairs, pair{
				i, p.ranges[i].weight + p.ranges[i+1].weight,
			})
		}
	}
	slices.SortStableFunc(pairs, func(a, b pair) int {
		return a.weight - b.weight
	})

	for _, pair := range pairs {
		left, right := &p.ranges[pair.index], &p.ranges[pair.index+1]
		if left.busy || right.busy {
			continue
		}
		left.busy, right.busy = true, true
		effects = append(effects, MergeEffect{
			left.Range, right.Range, right.resolved,
		})
	}

	return effects
}

// resolve marks and returns every range whose spends are worth resolving now.
func (p *Planner) resolve() []PlanEffect {
	if p.ResolveRatio == 0 {
		return nil
	}

	resolving := slices.ContainsFunc(p.ranges, func(r planned) bool {
		return r.resolving
	})
	var effects []PlanEffect
	complete := p.sealed >= 0 && p.gapless()
	below, next := 0, p.First
	for i := range p.ranges {
		r := &p.ranges[i]
		if r.From != next {
			break
		}
		if !r.resolved && !r.resolving {
			// The range that starts at the first block may be able
			// to take in this one, which resolves it too. When no
			// more blocks come, there is no reason to wait for the
			// range to grow, except by a merge that is due anyway.
			heavy := r.weight >= (below+p.ResolveRatio-1)/
				p.ResolveRatio

			// Idle cores don't wait for the neighbors to grow.
			// How light the range is says little about the work that
			// waits for it, because coins that are spent soon leave
			// no entry.
			urgent := p.idle && !resolving
			switch {
			case r.busy, i == 1 && p.worthMerging(0):
				return effects

			case urgent && (i+1 == len(p.ranges) ||
				!p.worthMerging(i)):

			case !heavy && !complete,
				!heavy && i+1 < len(p.ranges) &&
					(p.ranges[i+1].busy ||
						p.worthMerging(i)):

				return effects
			}
			r.busy, r.resolving, resolving = true, true, true
			prefix := make([]Range, i)
			for j := range prefix {
				prefix[j] = p.ranges[j].Range
			}
			effects = append(effects, ResolveEffect{r.Range, prefix})
		}
		below += r.weight
		next = r.To
	}

	return effects
}

// mergeable returns whether range i and the next may be merged at all. The
// matches of a merge are either all reported or all not, and so are those that
// the result still needs.
func (p *Planner) mergeable(i int) bool {
	if !p.adjacent(i) {
		return false
	}
	left, right := &p.ranges[i], &p.ranges[i+1]

	return left.From == p.First || left.resolved == right.resolved
}

// adjacent returns whether no block is missing between range i and the next.
func (p *Planner) adjacent(i int) bool {
	return i >= 0 && i+1 < len(p.ranges) &&
		p.ranges[i].To == p.ranges[i+1].From
}

// worthMerging returns whether range i and the next should be merged now.
func (p *Planner) worthMerging(i int) bool {
	left, right := &p.ranges[i], &p.ranges[i+1]
	if !p.mergeable(i) || left.busy || right.busy {
		return false
	}
	light, heavy := left.weight, right.weight
	if light > heavy {
		light, heavy = heavy, light
	}
	if heavy <= 2*light {
		return true
	}

	// Once nothing more comes, the lightest pairs go first, and the others
	// wait for them so that the heavy ranges are only copied at the end.
	if p.sealed >= 0 && p.gapless() {
		return p.lightest(i)
	}

	// The first range that isn't resolved can only grow to the right.
	if p.ResolveRatio > 0 && !left.resolved && p.adjacent(i-1) &&
		(p.ranges[i-1].resolved || p.ranges[i-1].resolving) &&
		left.weight < right.weight {

		return true
	}

	// The lighter range is boxed in if its other neighbor is there too,
	// and is at least as heavy.
	if left.weight < right.weight {
		return p.adjacent(i-1) &&
			p.ranges[i-1].weight >= right.weight
	}

	return p.adjacent(i+1) && p.ranges[i+2].weight >= left.weight
}

// gapless returns whether the known ranges cover every block below the seal.
func (p *Planner) gapless() bool {
	next := p.First
	for i := range p.ranges {
		if p.ranges[i].From != next {
			return false
		}
		next = p.ranges[i].To
	}

	return next == p.sealed
}

// lightest returns whether no other pair of neighbors weighs less than pair i.
func (p *Planner) lightest(i int) bool {
	weight := p.ranges[i].weight + p.ranges[i+1].weight
	for j := range len(p.ranges) - 1 {
		if p.mergeable(j) && p.ranges[j].weight+p.ranges[j+1].weight < weight {
			return false
		}
	}

	return true
}
