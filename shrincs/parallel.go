package shrincs

import (
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// Almost all of the time key generation spends, and all of the time a node
// cache spends moving to the next bottom subtree, goes to one-time public
// keys: a WOTS+C or WOTS-TW key is hundreds of hash calls, and each is
// independent of every other. The nodes above them cost one hash each. So
// this package computes the leaves of a tree on all CPUs and folds them into
// their parents on one.

// parLeaves returns leaf(t, i) for every i below count, computed on up to
// GOMAXPROCS workers. Each worker has its own hasher, takes the next index
// from a shared counter, and writes the result to the slot of that index, so
// the result does not depend on how the work was scheduled. A leaf here is a
// one-time public key or a whole small tree, tens of microseconds of work at
// the least, so a worker returns to the counter rarely even at one index a
// time. With one leaf or one CPU, it runs on the calling goroutine.
func parLeaves(pkSeed *node, count int,
	leaf func(t *hasher, i int) node) []node {

	out := make([]node, count)

	workers := min(runtime.GOMAXPROCS(0), count)
	if workers <= 1 {
		t := newHasher(pkSeed)
		for i := range out {
			out[i] = leaf(t, i)
		}

		return out
	}

	var (
		next atomic.Int64
		wg   sync.WaitGroup
	)
	for range workers {
		wg.Go(func() {
			t := newHasher(pkSeed)
			for {
				i := int(next.Add(1) - 1)
				if i >= count {
					return
				}
				out[i] = leaf(t, i)
			}
		})
	}
	wg.Wait()

	return out
}

// slRoot computes the stateless root, which is the root of the one XMSS tree
// in the top layer of the hypertree, from that tree's leaves. It is the node
// the tree's recursive definition gives. The leaves are left as they are.
func slRoot(pkSeed *node, leaves []node) node {
	const layer = sphxLayerCount - 1

	// Each parent is written over a slot whose children have been read,
	// since the parent of slots 2i and 2i+1 goes to slot i.
	row := slices.Clone(leaves)
	t := newHasher(pkSeed)
	for height := uint32(1); height <= sphxXMSSHeight; height++ {
		parents := row[:len(row)/2]
		for i := range parents {
			adrs := xmssTreeAddr(layer, 0, height, uint32(i))
			parents[i] = t.h2(&adrs, &row[2*i], &row[2*i+1])
		}
		row = parents
	}

	return row[0]
}
