// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"math/bits"
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// TestPlannerConverges feeds the planner ranges in a random order, and
// finishes merges in a random order. Whatever happens, it must only ask for
// merges of idle neighbors, keep few ranges around once all gaps are closed,
// and end with one range that covers everything.
func TestPlannerConverges(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := NewPlanner()
		p.ResolveRatio = rapid.SampledFrom([]int{0, 1, 8}).
			Draw(t, "ratio")
		weights := make(map[Range]int)
		resolved := make(map[Range]bool)
		var todo []Range
		total := 0
		numLeaves := rapid.IntRange(1, 200).Draw(t, "leaves")
		from := int32(0)
		for range numLeaves {
			to := from + rapid.Int32Range(1, 9).Draw(t, "len")
			todo = append(todo, Range{from, to})
			from = to
		}
		window := rapid.IntRange(1, numLeaves).Draw(t, "window")
		sealAfter := rapid.IntRange(0, numLeaves).Draw(t, "sealAfter")

		// Every range in use is an operand of one effect only, apart
		// from the prefix, which is only read.
		var flight []PlanEffect
		busy := make(map[Range]bool)
		use := func(r Range) {
			require.Contains(t, weights, r)
			require.False(t, busy[r])
			busy[r] = true
		}
		apply := func(event PlanEvent) {
			effects, err := p.Step(event)
			require.NoError(t, err)
			for _, effect := range effects {
				flight = append(flight, effect)
				switch e := effect.(type) {
				case MergeEffect:
					require.Equal(t, e.Left.To, e.Right.From)
					use(e.Left)
					use(e.Right)
					require.Equal(t, e.Quiet, resolved[e.Right])
					require.True(t, e.Left.From == 0 ||
						resolved[e.Left] ==
							resolved[e.Right])

				case ResolveEffect:
					use(e.Range)
					require.NotZero(t, p.ResolveRatio)
					require.False(t, resolved[e.Range])
					next := int32(0)
					for _, r := range e.Prefix {
						require.Contains(t, weights, r)
						require.Equal(t, next, r.From)
						next = r.To
					}
					require.Equal(t, next, e.Range.From)
				}
			}
		}
		sealed := false
		for steps := 0; !p.Done(); steps++ {
			require.Less(t, steps, 6*numLeaves+4)
			apply(Idle{rapid.Bool().Draw(t, "idle")})
			if !sealed && numLeaves-len(todo) >= sealAfter {
				apply(Seal{from})
				sealed = true
				continue
			}

			// If nothing is left to do, the planner is stuck.
			require.NotZero(t, len(todo)+len(flight))
			if len(flight) == 0 || len(todo) > 0 &&
				rapid.Bool().Draw(t, "build") {

				i := rapid.IntRange(
					0, min(window, len(todo))-1,
				).Draw(t, "leaf")
				r := todo[i]
				todo = append(todo[:i:i], todo[i+1:]...)
				w := rapid.IntRange(0, 100).Draw(t, "weight")
				weights[r] = w
				resolved[r] = r.From == 0
				total += w
				apply(Ready{r, w})
				continue
			}

			i := rapid.IntRange(0, len(flight)-1).Draw(t, "merge")
			effect := flight[i]
			flight = append(flight[:i:i], flight[i+1:]...)
			if e, ok := effect.(ResolveEffect); ok {
				busy[e.Range] = false
				resolved[e.Range] = true
				apply(Resolved{e.Range})
				continue
			}
			e := effect.(MergeEffect)
			r := Range{e.Left.From, e.Right.To}
			weights[r] = weights[e.Left] + weights[e.Right]
			resolved[r] = resolved[e.Left]
			delete(weights, e.Left)
			delete(weights, e.Right)
			apply(Ready{r, weights[r]})

			// Idle neighbors differ by more than a factor of two,
			// and no range is boxed in, so the weights rise to a
			// single peak and fall again.
			// This holds for the resolved ranges and for the others.
			if len(flight) == 0 && len(todo) == 0 {
				require.LessOrEqual(t, len(p.Ranges()),
					4*bits.Len(uint(total))+6)
			}
		}
		require.Equal(t, []Range{{0, from}}, p.Ranges())
		require.Empty(t, flight)
	})
}

// TestPlannerCost checks that ascending ranges are merged like a binary
// counter, so that an entry is copied a logarithmic number of times.
func TestPlannerCost(t *testing.T) {
	const (
		numLeaves = 1 << 12
		ratio     = 8
	)
	p := NewPlanner()
	p.ResolveRatio = ratio
	weights := make(map[Range]int)
	copied, read, waiting := 0, 0, 0.0
	var run func(event PlanEvent)
	run = func(event PlanEvent) {
		effects, err := p.Step(event)
		require.NoError(t, err)
		for _, effect := range effects {
			if e, ok := effect.(ResolveEffect); ok {
				for _, r := range e.Prefix {
					read += weights[r]
				}
				run(Resolved{e.Range})
				continue
			}
			e := effect.(MergeEffect)
			w := weights[e.Left] + weights[e.Right]
			copied += w
			r := Range{e.Left.From, e.Right.To}
			weights[r] = w
			run(Ready{r, w})
		}
	}
	for i := range int32(numLeaves) {
		r := Range{i, i + 1}
		weights[r] = 1
		run(Ready{r, 1})

		// Few of the newest blocks still wait for coins.
		done := int32(0)
		for _, r := range p.ranges {
			if r.resolved {
				done = r.To
			}
		}
		if i >= 64 {
			share := float64(i+1-done) / float64(i+1)
			waiting = max(waiting, share)
		}
	}
	run(Seal{numLeaves})
	require.True(t, p.Done())
	require.LessOrEqual(t, copied, numLeaves*2*bits.Len(numLeaves))
	t.Logf("%.1f copies and %.1f reads per entry, up to %.0f%% waiting",
		float64(copied)/numLeaves, float64(read)/numLeaves, 100*waiting)

	// Early on, the ratio bounds the reads. Then each range that is left at
	// the end may read everything below it once more, however light it is.
	require.LessOrEqual(t, read, (ratio+2)*numLeaves)
	require.LessOrEqual(t, waiting, 0.25)
}

// TestPlannerIdle checks that a light range is resolved once the checks are idle, but
// only one at a time.
func TestPlannerIdle(t *testing.T) {
	p := NewPlanner()
	p.ResolveRatio = 8
	step := func(e PlanEvent) []PlanEffect {
		effects, err := p.Step(e)
		require.NoError(t, err)

		return effects
	}
	first, second, third := Range{0, 9}, Range{9, 12}, Range{12, 13}
	require.Empty(t, step(Ready{first, 1000}))
	require.Empty(t, step(Ready{second, 9}))
	require.Empty(t, step(Ready{third, 1}))
	require.Equal(t, []PlanEffect{
		ResolveEffect{second, []Range{first}},
	}, step(Idle{true}))
	require.Equal(t, []PlanEffect{
		ResolveEffect{third, []Range{first, second}},
	}, step(Resolved{second}))
	require.Empty(t, step(Idle{false}))
	require.Empty(t, step(Resolved{third}))
}

// TestPlannerRejects checks that contradicting events are refused.
func TestPlannerRejects(t *testing.T) {
	p := NewPlanner()
	step := func(e PlanEvent) error { _, err := p.Step(e); return err }
	require.NoError(t, step(Ready{Range{0, 5}, 1}))
	require.Error(t, step(Ready{Range{0, 5}, 1}))
	require.Error(t, step(Ready{Range{4, 6}, 1}))
	require.Error(t, step(Ready{Range{7, 7}, 1}))
	require.NoError(t, step(Ready{Range{5, 9}, 100}))
	require.Error(t, step(Ready{Range{0, 9}, 101}), "no merge was asked")
	require.Error(t, step(Resolved{Range{5, 9}}), "it was not asked")
	require.Error(t, step(Seal{8}))
	require.NoError(t, step(Seal{9}))
	require.Error(t, step(Ready{Range{9, 10}, 1}))
}
