package shrincs

import (
	"fmt"
	"runtime"
	"testing"

	"pgregory.net/rapid"
)

// withProcs runs f once with GOMAXPROCS at one and once at a value above
// one, so that both the inline and the parallel path of parLeaves run. It
// changes a process-wide setting, so a test that calls it must not be
// parallel.
func withProcs(t *testing.T, f func(t *testing.T)) {
	for _, procs := range []int{1, max(runtime.NumCPU(), 4)} {
		t.Run(fmt.Sprintf("procs=%d", procs), func(t *testing.T) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
			f(t)
		})
	}
}

// TestParLeavesMatchesLoop checks that parLeaves returns what a plain loop
// over the indexes does, for every count and chunk size.
func TestParLeavesMatchesLoop(t *testing.T) {
	var pkSeed node
	leaf := func(t *hasher, i int) node {
		var x node
		adrs := fxmssTreeAddr(0, uint64(i))
		return t.f(&adrs, &x)
	}

	withProcs(t, func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			count := rapid.IntRange(0, 300).Draw(t, "count")
			chunk := rapid.IntRange(1, 20).Draw(t, "chunk")

			got := parLeaves(&pkSeed, count, chunk, leaf)
			if len(got) != count {
				t.Fatalf("%d leaves, want %d", len(got), count)
			}
			h := newHasher(&pkSeed)
			for i := range count {
				if got[i] != leaf(h, i) {
					t.Fatalf("leaf %d differs", i)
				}
			}
		})
	})
}

// TestSLRootMatchesXMSSNode checks the parallel stateless root against
// xmssNode, which defines it.
func TestSLRootMatchesXMSSNode(t *testing.T) {
	seed := cacheTestSeed()
	var skSeed, pkSeed node
	copy(skSeed[:], seed[0:16])
	copy(pkSeed[:], seed[32:48])

	want := newHasher(&pkSeed).xmssNode(
		&skSeed, 0, sphxXMSSHeight, sphxLayerCount-1, 0,
	)
	withProcs(t, func(t *testing.T) {
		if got := slRoot(&pkSeed, &skSeed); got != want {
			t.Fatalf("stateless root differs")
		}
	})
}

// BenchmarkSLRoot times the stateless root, the fixed cost of every key.
func BenchmarkSLRoot(b *testing.B) {
	var skSeed, pkSeed node
	for b.Loop() {
		slRoot(&pkSeed, &skSeed)
	}
}
