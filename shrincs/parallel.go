package shrincs

// This file holds the worker pool that computes independent tree leaves on
// every CPU. It lives apart from the tree code because a hasher is not safe
// for concurrent use: the pool is the one place that gives each goroutine a
// hasher of its own.

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// parLeaves computes leaf(t, i) for every i below count and returns the
// results in index order. It runs on min(GOMAXPROCS, chunks) workers, each
// with its own hasher keyed to pkSeed, which take chunk consecutive indexes
// at a time from a shared counter and write each result into its own slot,
// so the output does not depend on the schedule. With one chunk or with
// GOMAXPROCS 1 it runs inline and starts no goroutine.
func parLeaves(pkSeed *node, count, chunk int,
	leaf func(t *hasher, i int) node) []node {

	out := make([]node, count)
	workers := min(runtime.GOMAXPROCS(0), (count+chunk-1)/chunk)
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
				start := int(next.Add(int64(chunk))) - chunk
				if start >= count {
					return
				}
				for i := start; i < min(start+chunk, count); i++ {
					out[i] = leaf(t, i)
				}
			}
		})
	}
	wg.Wait()

	return out
}
