package shrincs

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// Almost all of the time key generation spends, and all of the time a node
// cache spends moving to the next bottom subtree, goes to one-time public
// keys: a WOTS+C or WOTS-TW key is hundreds of hash calls, and each is
// independent of every other. The nodes above them cost one hash each. So
// this package computes the leaves of a tree on all CPUs and folds them into
// their parents on one.

// leafChunk is the number of one-time keys a worker takes at a time. A key
// costs tens of microseconds, so a worker returns to the shared counter
// rarely even at one key a time, and the last worker to finish idles the
// others for at most one key.
const leafChunk = 1

// parLeaves returns leaf(t, i) for every i below count, computed on up to
// GOMAXPROCS workers. Each worker has its own hasher, takes the next chunk
// of indexes from a shared counter, and writes each result to the slot of
// its index, so the result does not depend on how the work was scheduled.
// When there is one chunk or one CPU, it runs on the calling goroutine.
func parLeaves(pkSeed *node, count, chunk int,
	leaf func(t *hasher, i int) node) []node {

	out := make([]node, count)

	chunks := (count + chunk - 1) / chunk
	workers := min(runtime.GOMAXPROCS(0), chunks)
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
				start := int(next.Add(1)-1) * chunk
				if start >= count {
					return
				}
				end := min(start+chunk, count)
				for i := start; i < end; i++ {
					out[i] = leaf(t, i)
				}
			}
		})
	}
	wg.Wait()

	return out
}

// slRoot computes the stateless root, which is the root of the one XMSS tree
// in the top layer of the hypertree. It is xmssNode at that tree's root,
// with the leaves computed by parLeaves.
func slRoot(pkSeed, skSeed *node) node {
	const layer = sphxLayerCount - 1

	row := parLeaves(pkSeed, 1<<sphxXMSSHeight, leafChunk,
		func(t *hasher, i int) node {
			return t.wotsTWPubKey(skSeed, layer, 0, uint32(i))
		},
	)

	// Each parent is written over a slot whose children have been read,
	// since the parent of slots 2i and 2i+1 goes to slot i.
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
