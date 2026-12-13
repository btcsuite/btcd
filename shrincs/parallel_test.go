package shrincs

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"

	"pgregory.net/rapid"
)

// refFxmssNode is the definition of an FXMSS node: the root of the layout
// tr placed at (index, depth) of the whole tree, computed by recursion on one
// hasher. The parallel builders must agree with it.
func refFxmssNode(t *hasher, ls *leafSecret, tr *Tree, index uint64,
	depth uint8) node {

	height := FXMSSHeight - depth
	if tr.depth == 0 {
		return t.wotsCPubKey(ls, height, index)
	}

	l, r := tr.children()
	left := refFxmssNode(t, ls, &l, index<<1, depth+1)
	right := refFxmssNode(t, ls, &r, index<<1+1, depth+1)
	adrs := fxmssTreeAddr(height, index)

	return t.h2(&adrs, &left, &right)
}

// refFxmssAuthPath appends the authentication path of leaf to sig, with
// every sibling computed by refFxmssNode.
func refFxmssAuthPath(sig []byte, t *hasher, ls *leafSecret, tr *Tree,
	leaf Leaf) []byte {

	start := len(sig)
	sig = append(sig, make([]byte, int(leaf.depth)*n)...)
	path := sig[start:]

	var (
		cur   = *tr
		index uint64
	)
	for depth := range leaf.depth {
		l, r := cur.children()

		var sibling node
		if leaf.index>>(leaf.depth-depth-1)&1 == 0 {
			sibling = refFxmssNode(t, ls, &r, index<<1+1, depth+1)
			cur, index = l, index<<1
		} else {
			sibling = refFxmssNode(t, ls, &l, index<<1, depth+1)
			cur, index = r, index<<1+1
		}
		copy(path[int(leaf.depth-depth-1)*n:], sibling[:])
	}

	return sig
}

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
		sk := PrivateKey{skSeed: skSeed}
		sk.pub.pkSeed = pkSeed
		if got := slRoot(&pkSeed, sk.topLayerLeaves()); got != want {
			t.Fatalf("stateless root differs")
		}
	})
}

// checkFXMSSBuilders checks the root that fxmssNode and a node cache with
// bottom subtrees of the given height compute for tr, and the
// authentication path that fxmssAuthPath and the cache give for every leaf,
// against the recursive definitions.
func checkFXMSSBuilders(t *rapid.T, seed []byte, tr Tree, bottom uint8) {
	var skSeed, pkSeed node
	copy(skSeed[:], seed[0:16])
	copy(pkSeed[:], seed[32:48])
	ls := newLeafSecret(&skSeed, &tr)
	h := newHasher(&pkSeed)

	want := refFxmssNode(h, &ls, &tr, 0, 0)
	if got := h.fxmssNode(&pkSeed, &ls, &tr, 0, 0); got != want {
		t.Fatalf("fxmssNode differs")
	}
	if !tr.cacheable() {
		return
	}

	c, err := newNodeCache(&pkSeed, &ls, &tr, bottom)
	if err != nil {
		t.Fatal(err)
	}
	if c.root != want {
		t.Fatalf("node cache root differs")
	}

	last, _ := tr.MaxStateCounter()
	for ctr := uint64(0); ctr <= last; ctr++ {
		leaf, _ := tr.Leaf(ctr)
		want := refFxmssAuthPath(nil, h, &ls, &tr, leaf)
		got := h.fxmssAuthPath(nil, &pkSeed, &ls, &tr, leaf)
		if !bytes.Equal(got, want) {
			t.Fatalf("counter %d: fxmssAuthPath differs", ctr)
		}
		got = c.authPath(nil, &pkSeed, &ls, &tr, leaf)
		if !bytes.Equal(got, want) {
			t.Fatalf("counter %d: cached path differs", ctr)
		}
	}
}

// TestFXMSSBuildersMatchDefinition checks the parallel FXMSS builders
// against the recursive definitions for random layouts, and for a balanced
// tree deeper than one bottom subtree, on one CPU and on many.
func TestFXMSSBuildersMatchDefinition(t *testing.T) {
	withProcs(t, func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			tr := drawTree(t, 5, "tree")
			seed := rapid.SliceOfN(
				rapid.Byte(), SeedSize, SeedSize,
			).Draw(t, "seed")
			bottom := rapid.Uint8Range(1, 3).Draw(t, "bottom")

			checkFXMSSBuilders(t, seed, tr, bottom)
		})

		// The uncached builder splits a balanced part deeper than
		// cacheBottomLevels into bottom subtrees.
		var skSeed, pkSeed node
		copy(skSeed[:], cacheTestSeed()[0:16])
		copy(pkSeed[:], cacheTestSeed()[32:48])
		tr, err := Balanced(cacheBottomLevels + 1)
		if err != nil {
			t.Fatal(err)
		}
		ls := newLeafSecret(&skSeed, &tr)
		h := newHasher(&pkSeed)
		want := refFxmssNode(h, &ls, &tr, 0, 0)
		if h.fxmssNode(&pkSeed, &ls, &tr, 0, 0) != want {
			t.Fatalf("fxmssNode of a deep balanced tree differs")
		}
	})
}

// BenchmarkSLRoot times the stateless root, the fixed cost of every key.
func BenchmarkSLRoot(b *testing.B) {
	for b.Loop() {
		var sk PrivateKey
		slRoot(&sk.pub.pkSeed, sk.topLayerLeaves())
	}
}
