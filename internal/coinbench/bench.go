// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinbench

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Store is what is measured.
type Store interface {
	// Load stores the first coins, sorted by key, in an empty store. They
	// must be durable when it returns.
	Load(rows iter.Seq2[[]byte, []byte]) error

	// Get returns the value of a coin, or nil if there is none. It is safe
	// for concurrent access.
	Get(key []byte) ([]byte, error)

	// PutSpent stores the spend journal of a block. It must be durable after
	// the next Flush.
	PutSpent(hash [32]byte, journal []byte) error

	// Flush adds and removes coins, in no particular order. When it returns,
	// that must be durable, and a crash before must have no effect at all.
	Flush(puts []Row, deletes [][]byte) error

	Close() error
}

// Config says how much to do.
type Config struct {
	// Dir is where the store is. It must be empty or not exist.
	Dir string

	// Open opens the store in a directory, which is empty at first.
	Open func(dir string) (Store, error)

	// Coins is the number of coins to start with. Mainnet has about 165
	// million.
	Coins uint64

	// Journals is the number of spend journal entries to start with.
	Journals int

	// Lookups is the number of coins to look up in each such phase.
	Lookups int

	// Blocks is the number of blocks to connect, and FlushEvery how many of
	// them have their coins in memory before these are flushed.
	Blocks, FlushEvery int

	// Readers is the number of goroutines that look up the coins of a block.
	// btcd uses one.
	Readers int

	// CoinsOnly leaves out the spend journals of the blocks.
	CoinsOnly bool

	// Out gets a line for each phase.
	Out io.Writer
}

// bench is a running benchmark.
type bench struct {
	Config
	store Store
}

// usage is what the process has used so far.
type usage struct {
	time          time.Time
	cpu           time.Duration
	read, written int64
}

// procValue returns a number from a file in /proc/self, or zero.
func procValue(file, name string) int64 {
	data, _ := os.ReadFile("/proc/self/" + file)
	for line := range strings.Lines(string(data)) {
		var n int64
		if rest, ok := strings.CutPrefix(line, name+":"); ok {
			_, _ = fmt.Sscan(rest, &n)
			return n
		}
	}

	return 0
}

func now() usage {
	return usage{
		time: time.Now(),
		cpu:  cpuTime(),
		read: procValue("io", "read_bytes"),
		written: procValue("io", "write_bytes") -
			procValue("io", "cancelled_write_bytes"),
	}
}

// phase runs a part of the benchmark and prints what it used. The function may
// return more to print.
func (b *bench) phase(name string, run func() (string, error)) error {
	start := now()
	extra, err := run()
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	end := now()
	_, err = fmt.Fprintf(b.Out, "%-13s %8.2f s  cpu %7.2f s  read %6d MB  "+
		"written %6d MB  rss %5d MB  %s\n", name,
		end.time.Sub(start.time).Seconds(), (end.cpu - start.cpu).Seconds(),
		(end.read-start.read)>>20, (end.written-start.written)>>20,
		procValue("status", "VmRSS")>>10, extra)

	return err
}

// settle waits until the store has written nothing for two seconds.
func (b *bench) settle() (string, error) {
	last, since := now().written, time.Now()
	for time.Since(since) < 2*time.Second {
		time.Sleep(100 * time.Millisecond)
		if n := now().written; n != last {
			last, since = n, time.Now()
		}
	}

	return "", nil
}

// reopen closes the store and opens it, with nothing cached.
func (b *bench) reopen(coin uint64) (string, error) {
	start := time.Now()
	if err := b.store.Close(); err != nil {
		return "", err
	}
	closed := time.Since(start)
	b.store = nil
	runtime.GC()
	if err := dropCaches(b.Dir); err != nil {
		return "", err
	}

	start = time.Now()
	var err error
	if b.store, err = b.Open(b.Dir); err != nil {
		return "", err
	}
	opened := time.Since(start)
	if err := b.check(coin); err != nil {
		return "", err
	}

	return fmt.Sprintf("close %.3f s, open %.3f s, first coin %.1f ms",
		closed.Seconds(), opened.Seconds(),
		(time.Since(start)-opened).Seconds()*1e3), nil
}

// check looks up a coin that must be there.
func (b *bench) check(id uint64) error {
	value, err := b.store.Get(CoinKey(id))
	if err == nil && !bytes.Equal(value, CoinValue(id)) {
		err = fmt.Errorf("wrong value %x for coin %d", value, id)
	}

	return err
}

// latencies describes how long operations took.
func latencies(took []time.Duration) string {
	if len(took) == 0 {
		return "none"
	}
	slices.Sort(took)
	sum := time.Duration(0)
	for _, t := range took {
		sum += t
	}
	at := func(q float64) time.Duration {
		i := min(int(q*float64(len(took))), len(took)-1)
		return took[i].Round(100 * time.Nanosecond)
	}

	return fmt.Sprintf("mean %v  p50 %v  p99 %v  p99.9 %v  max %v",
		(sum / time.Duration(len(took))).Round(100*time.Nanosecond),
		at(0.5), at(0.99), at(0.999), at(1))
}

// lookups calls get with 0 to n-1 on some goroutines, and returns how long each
// call took.
func lookups(n, workers int, get func(i int) error) ([]time.Duration, error) {
	var (
		wg   sync.WaitGroup
		next atomic.Int64
		took = make([]time.Duration, n)
		errs = make([]error, workers)
	)
	for w := range workers {
		wg.Go(func() {
			for errs[w] == nil {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				start := time.Now()
				errs[w] = get(i)
				took[i] = time.Since(start)
			}
		})
	}
	wg.Wait()

	return took, errors.Join(errs...)
}

// size returns the number and size of the files of the store.
func (b *bench) size() (string, error) {
	files, bytes := 0, int64(0)
	err := filepath.WalkDir(b.Dir, func(_ string, d fs.DirEntry,
		err error) error {

		// The store may remove files at any time.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		files++
		bytes += info.Size()

		return nil
	})

	return fmt.Sprintf("%d MB in %d files", bytes>>20, files), err
}

// connect connects blocks as btcd does at the tip: it looks up the coins of a
// block, keeps what changes in memory, and flushes that every so often. It
// prints how long the blocks and flushes took.
func (b *bench) connect(c *Chain) (string, error) {
	var (
		fresh                   = make(map[uint64]struct{})
		deletes                 [][]byte
		single                  []time.Duration
		gets, journals, flushes []time.Duration
	)
	for height := range b.Blocks {
		spent, created := c.Block()
		var stored []uint64
		for _, id := range spent {
			if _, ok := fresh[id]; ok {
				delete(fresh, id)
				continue
			}
			stored = append(stored, id)
			deletes = append(deletes, CoinKey(id))
		}
		start := time.Now()
		took, err := lookups(len(stored), b.Readers, func(i int) error {
			return b.check(stored[i])
		})
		if err != nil {
			return "", err
		}
		gets = append(gets, time.Since(start))
		single = append(single, took...)
		for _, id := range created {
			fresh[id] = struct{}{}
		}

		hash, data := Journal(b.Journals + height)
		start = time.Now()
		if !b.CoinsOnly {
			err := b.store.PutSpent(hash, data)
			if err != nil {
				return "", err
			}
		}
		journals = append(journals, time.Since(start))

		if (height+1)%b.FlushEvery != 0 {
			continue
		}
		puts := make([]Row, 0, len(fresh))
		for id := range fresh {
			puts = append(puts, Row{CoinKey(id), CoinValue(id)})
		}
		start = time.Now()
		if err := b.store.Flush(puts, deletes); err != nil {
			return "", err
		}
		flushes = append(flushes, time.Since(start))
		clear(fresh)
		deletes = nil
	}

	return fmt.Sprintf("%d stored coins/block\n"+
		"    coin          %s\n    block's coins %s\n"+
		"    journal       %s\n    flush         %s",
		len(single)/b.Blocks, latencies(single), latencies(gets),
		latencies(journals), latencies(flushes)), nil
}

// Run runs all phases.
func Run(cfg Config) (err error) {
	b := &bench{Config: cfg}
	if b.store, err = b.Open(b.Dir); err != nil {
		return err
	}
	defer func() {
		if b.store != nil {
			err = errors.Join(err, b.store.Close())
		}
	}()

	// The chain spends the old coins in the order of OldCoin. The lookups
	// use others, from the end of that order.
	c := NewChain(b.Coins)
	coin := func(i int) uint64 { return c.OldCoin(b.Coins - 1 - uint64(i)) }
	run := func(workers int, get func(i int) error) (string, error) {
		start := time.Now()
		took, err := lookups(b.Lookups, workers, get)
		return fmt.Sprintf("%8.0f/s  %s", float64(b.Lookups)/
			time.Since(start).Seconds(), latencies(took)), err
	}
	lookup := func(from, workers int) func() (string, error) {
		return func() (string, error) {
			return run(workers, func(i int) error {
				return b.check(coin(from + i))
			})
		}
	}
	absent := func(id func(i int) uint64) func() (string, error) {
		return func() (string, error) {
			return run(1, func(i int) error {
				key := CoinKey(id(i))
				value, err := b.store.Get(key)
				if err == nil && value != nil {
					err = fmt.Errorf("a value for the "+
						"missing coin %x", key)
				}
				return err
			})
		}
	}
	missing := absent(func(i int) uint64 { return 1<<40 + uint64(i) })

	// If fewer coins were spent than are looked up, some are repeated.
	spent := absent(func(i int) uint64 {
		return c.OldCoin(uint64(i) % max(c.numOld, 1))
	})
	n := b.Lookups
	for _, p := range []struct {
		name string
		cold bool
		run  func() (string, error)
	}{
		{"journal", false, func() (string, error) {
			for i := range b.Journals {
				hash, data := Journal(i)
				err := b.store.PutSpent(hash, data)
				if err != nil {
					return "", err
				}
			}
			return "", b.store.Flush(nil, nil)
		}},
		{"load", false, func() (string, error) {
			return "", b.store.Load(SortedCoins(b.Coins))
		}},
		{"settle", false, b.settle},
		{"size", false, b.size},
		{"reopen", false, func() (string, error) {
			return b.reopen(coin(0))
		}},
		{"cold gets", true, lookup(0, 1)},
		{"warm gets", false, lookup(0, 1)},
		{"cold gets x8", true, lookup(n, 8)},
		{"warm gets x8", false, lookup(n, 8)},
		{"cold missing", true, missing},
		{"warm missing", false, missing},
		{"blocks", true, func() (string, error) {
			return b.connect(c)
		}},
		{"settle", false, b.settle},
		{"size", false, b.size},
		{"stats", false, func() (string, error) {
			s, ok := b.store.(*coinStore)
			if !ok {
				return "", nil
			}
			return fmt.Sprintf("%+v", s.Stats()), nil
		}},
		{"reopen", false, func() (string, error) {
			return b.reopen(coin(0))
		}},
		{"cold gets", true, lookup(2*n, 1)},
		{"cold spent", true, spent},
	} {
		if p.cold {
			if err := dropCaches(b.Dir); err != nil {
				return err
			}
		}
		if err := b.phase(p.name, p.run); err != nil {
			return err
		}
	}

	return nil
}
