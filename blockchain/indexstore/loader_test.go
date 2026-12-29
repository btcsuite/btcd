// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
)

// TestLoader adds blocks in a random order from several goroutines, with a crash and
// some restarts in between. All blocks that were there after the last Sync have to
// stay, and in the end the store must be the same as one that connected them.
func TestLoader(t *testing.T) {
	runs := 100
	if testing.Short() {
		runs = 15
	}
	for seed := range runs {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			testLoader(t, uint64(seed))
		})
	}
}

func testLoader(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 3))
	var m model
	for h := range 60 + rng.IntN(100) {
		m = append(m, randomBlock(rng, int32(h), 30))
	}
	bulk := func() Options {
		opts := testOptions(rng)
		opts.Bulk = true
		return opts
	}
	fs := newMemFS()
	order := rng.Perm(len(m))
	durable := map[int]bool{}
	for done := false; !done; {
		s, err := open(fs, bulk())
		if err != nil {
			t.Fatal(err)
		}
		l, err := NewLoader(s, DefaultPending)
		if err != nil {
			t.Fatal(err)
		}
		l.spanSize, l.maxSize = 1+rng.IntN(100_000), rng.IntN(400_000)
		for h := range durable {
			if got, _ := l.Hash(int32(h)); got != m[h].Hash {
				t.Fatalf("block %d is lost", h)
			}
		}

		// Everything is added again, as a sync does after a restart.
		rng.Shuffle(len(order), func(i, j int) {
			order[i], order[j] = order[j], order[i]
		})
		stop := len(order)
		if rng.IntN(2) == 0 {
			stop = rng.IntN(len(order))
		}
		if rng.IntN(2) == 0 {
			fs.mu.Lock()
			fs.crashAt = fs.steps + rng.IntN(60)
			fs.mu.Unlock()
		}
		for part := range slices.Chunk(order[:stop], 40) {
			var wg sync.WaitGroup
			errs := make([]error, 3)
			for w := range errs {
				wg.Go(func() {
					for i := w; i < len(part); i += len(errs) {
						p, err := s.Prepare(&m[part[i]].Block)
						if err == nil {
							err = l.Add(p)
						}
						if err != nil {
							errs[w] = err
							return
						}
					}
				})
			}
			wg.Wait()
			err := errors.Join(append(errs, l.Sync())...)
			if err != nil {
				if !fs.crashed() {
					t.Fatal(err)
				}
				break
			}
			for _, h := range part {
				durable[h] = true
			}
		}
		if err := s.Close(); err != nil && !fs.crashed() {
			t.Fatal(err)
		}
		if fs.open != 0 {
			t.Fatalf("%d files are open", fs.open)
		}
		done = stop == len(order) && !fs.crashed()
		if fs.crashed() || rng.IntN(2) == 0 {
			fs = fs.crash(rng)
		}
		fs.crashAt = -1

		// The normal sync may have to go on from there.
		if !done && rng.IntN(4) == 0 {
			done = true
		}
	}

	s, err := open(fs, testOptions(rng))
	if err != nil {
		t.Fatal(err)
	}
	if len(durable) == len(m) && int(s.End()) != len(m) {
		t.Fatalf("%d of %d blocks", s.End(), len(m))
	}
	for h := range s.End() {
		if hash, ok, err := s.BlockHash(h); err != nil || !ok ||
			hash != m[h].Hash {

			t.Fatalf("block %d: %v %v", h, ok, err)
		}
	}
	if err := catchUp(t, s, m); err != nil {
		t.Fatal(err)
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	m.check(t, rng, snap)
	snap.Release()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
