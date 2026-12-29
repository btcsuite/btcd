// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
)

// smallMerge is the number of entries below which a merge runs on a single
// core, because splitting it up would cost more than it saves.
const smallMerge = 1 << 16

// ErrStopped is returned by an engine that was stopped.
var ErrStopped = errors.New("engine stopped")

// EngineConfig configures an Engine.
type EngineConfig struct {
	// Store holds the deltas that are too large for memory.
	Store *Store

	// Workers is the number of cores to use.
	Workers int

	// SkipCoinBase is passed to Build.
	SkipCoinBase func(int32) bool

	// Match receives every match. See Matcher.
	Match Matcher

	// ResolveRatio is passed to the Planner.
	ResolveRatio int

	// Built is called with the delta of the blocks of each Add, before it
	// is merged with any other, and from the goroutine that has built it. It
	// may be nil.
	Built func(*Delta) error
}

// EngineStats says how an engine has spent its time.
type EngineStats struct {
	// Builds, Merges and Resolves count finished operations.
	Builds, Merges, Resolves int

	// Copied is the number of entries that merges have written.
	Copied int64

	// Written is the number of bytes of delta files that the store has
	// written.
	Written int64

	// Read is the number of entries that were read to resolve spends.
	Read int64

	// The times add up over all cores.
	BuildTime, MergeTime, ResolveTime time.Duration
}

// restAfter bounds the share of the time in which the engine reads the coins of earlier
// blocks only because the caller is idle.
const restAfter = 3

// Engine executes the plan of a Planner. Blocks go in with Add, in ranges that
// may come in any order, and the delta of the whole chain comes out of Wait.
type Engine struct {
	cfg EngineConfig

	// tokens holds one token for each core that is not in use.
	tokens chan struct{}
	wg     sync.WaitGroup

	mu      sync.Mutex
	planner *Planner
	deltas  map[Range]*Delta

	// pins counts the readers of a delta, and merged holds the deltas that
	// can be removed when the last of them is done.
	pins   map[*Delta]int
	merged map[*Delta]bool

	// running counts the builds, merges and resolves that are going on.
	running int

	// idle is what the last SetIdle said. It is passed to the planner when at
	// least restAfter times the duration of the last resolve has gone by since
	// its end, and restUntil is that time. timer waits for it.
	idle      bool
	restUntil time.Time
	timer     *time.Timer

	stats EngineStats
	err   error

	// done is closed by the first error, or when the plan is complete.
	done     chan struct{}
	doneOnce sync.Once
}

// NewEngine returns an engine that is ready for blocks.
func NewEngine(cfg EngineConfig) *Engine {
	e := &Engine{
		cfg:     cfg,
		tokens:  make(chan struct{}, cfg.Workers),
		planner: NewPlanner(),
		deltas:  make(map[Range]*Delta),
		pins:    make(map[*Delta]int),
		merged:  make(map[*Delta]bool),
		done:    make(chan struct{}),
	}
	e.planner.ResolveRatio = cfg.ResolveRatio
	if cfg.Store != nil {
		e.planner.First = cfg.Store.First
	}

	return e
}

// Add builds the delta of consecutive blocks. It returns once a core has taken
// up the work, which is what keeps a fast source of blocks from getting ahead
// of validation. A failure is reported by Wait, and by the next Add.
func (e *Engine) Add(from int32, blocks []*btcutil.Block) error {
	if err := e.acquire(); err != nil {
		return err
	}

	// Wait may already be over after a failure. The lock makes sure that
	// nothing is started any more then.
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case <-e.done:
		e.release()
		if e.err != nil {
			return e.err
		}
		return ErrStopped
	default:
	}
	e.running++
	e.wg.Go(func() {
		defer e.release()

		start := time.Now()
		d, err := Build(
			e.cfg.Store.Salt, from, blocks, e.cfg.SkipCoinBase,
			e.cfg.Match,
		)
		if err == nil && e.cfg.Built != nil {
			err = e.cfg.Built(d)
		}
		if err != nil {
			e.fail(fmt.Errorf("blocks %d to %d: %w", from,
				int(from)+len(blocks)-1, err))
			return
		}

		e.mu.Lock()
		e.stats.Builds++
		e.stats.BuildTime += time.Since(start)
		e.deltas[d.Range()] = d
		e.step(Ready{d.Range(), d.NumCreates() + d.NumSpends()})
		e.running--
		e.mu.Unlock()
	})

	return nil
}

// Restore adds deltas on disk that an earlier engine has made, instead of Add. The
// store must have the same salt as that of the earlier engine. The matches within
// each delta are not reported again. The files stay until Unpin, like after Pin.
func (e *Engine) Restore(deltas []*Delta) {
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, d := range deltas {
		e.deltas[d.Range()] = d
		e.pins[d]++
	}
	for _, d := range deltas {
		e.step(Ready{d.Range(), d.NumCreates() + d.NumSpends()})
	}
}

// Pin returns all deltas on disk that would let another engine go on from here,
// in the order of their ranges. All matches between blocks of the same delta
// have been reported by now. The files stay until Unpin, even if the deltas are
// merged.
//
// Pin and Unpin also work after Wait has returned.
func (e *Engine) Pin() []*Delta {
	e.mu.Lock()
	defer e.mu.Unlock()

	var pinned []*Delta
	for _, d := range e.deltas {
		if d.OnDisk() {
			e.pins[d]++
			pinned = append(pinned, d)
		}
	}
	slices.SortFunc(pinned, func(a, b *Delta) int {
		return cmp.Compare(a.from, b.from)
	})

	return pinned
}

// PinAll is like Pin for all deltas, and writes those in memory to disk first.
// Everything goes on meanwhile. It must not be called concurrently with itself.
func (e *Engine) PinAll() ([]*Delta, error) {
	e.mu.Lock()
	pinned := make([]*Delta, 0, len(e.deltas))
	for _, d := range e.deltas {
		e.pins[d]++
		pinned = append(pinned, d)
	}
	e.mu.Unlock()
	slices.SortFunc(pinned, func(a, b *Delta) int {
		return cmp.Compare(a.from, b.from)
	})

	for i, d := range pinned {
		if d.OnDisk() {
			continue
		}
		written, err := e.cfg.Store.Write(d)
		if err != nil {
			return nil, errors.Join(err, e.unpin(pinned))
		}

		// The file takes the place of the delta, unless that was merged in
		// the meantime. A merge that has started goes on with the old one.
		e.mu.Lock()
		e.pins[written]++
		if e.deltas[d.Range()] == d {
			e.deltas[d.Range()] = written
		} else {
			e.merged[written] = true
		}
		e.mu.Unlock()
		pinned[i] = written
		if err := e.unpin([]*Delta{d}); err != nil {
			return nil, errors.Join(err, e.unpin(pinned))
		}
	}

	return pinned, nil
}

// Unpin takes back a Pin, PinAll or Restore.
func (e *Engine) Unpin(pinned []*Delta) error {
	return e.unpin(pinned)
}

// Close closes the files of all deltas and leaves them where they are. It is for
// an engine whose Wait has failed.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	var errs []error
	for _, d := range e.deltas {
		errs = append(errs, d.Close())
	}
	for d := range e.merged {
		errs = append(errs, d.Close())
	}
	clear(e.deltas)
	clear(e.merged)

	return errors.Join(errs...)
}

// Seal says that the chain ends below height to, and that every range has been
// added or is about to be.
func (e *Engine) Seal(to int32) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.step(Seal{to})
}

// SetIdle says whether the caller has nothing to do until there are more matches. The
// engine then looks for them earlier than it would otherwise, which means more reads.
func (e *Engine) SetIdle(idle bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.idle = idle
	e.tellIdle()
}

// tellIdle tells the planner whether the caller is idle, as soon as the last resolve is
// long enough ago. The caller holds mu.
func (e *Engine) tellIdle() {
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	select {
	case <-e.done:
		// Wait may be over, so nothing is started any more.
		return
	default:
	}
	rest := time.Until(e.restUntil)
	if e.idle && rest > 0 {
		e.timer = time.AfterFunc(rest, func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.tellIdle()
		})
	}
	e.step(Idle{e.idle && rest <= 0})
}

// Wait returns the delta of the whole chain once Seal has been called and all
// work is done, or the first error. The caller must check that the delta has
// no spends left. After an error it must call Close.
func (e *Engine) Wait() (*Delta, error) {
	<-e.done
	e.wg.Wait()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return nil, e.err
	}

	return e.deltas[e.planner.Ranges()[0]], nil
}

// Stop abandons the work. Wait returns ErrStopped, unless it is too late.
func (e *Engine) Stop() { e.fail(ErrStopped) }

// Busy returns whether the engine still works on what was added. If it doesn't, no
// match will come without another Add. It doesn't after a failure, which the next Add
// reports.
func (e *Engine) Busy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.running > 0 && e.err == nil
}

// Stats returns how much work has been done so far.
func (e *Engine) Stats() EngineStats {
	e.mu.Lock()
	defer e.mu.Unlock()

	stats := e.stats
	stats.Written = e.cfg.Store.Written()

	return stats
}

// step feeds the planner and starts what it asks for. The caller holds mu.
func (e *Engine) step(event PlanEvent) {
	effects, err := e.planner.Step(event)
	if err != nil {
		e.failLocked(err)
		return
	}
	for _, effect := range effects {
		switch effect := effect.(type) {
		case MergeEffect:
			left := e.deltas[effect.Left]
			right := e.deltas[effect.Right]
			match := e.cfg.Match
			if effect.Quiet {
				match = nil
			}
			e.running++
			e.wg.Go(func() { e.merge(left, right, match) })

		case ResolveEffect:
			d := e.deltas[effect.Range]
			prefix := make([]*Delta, len(effect.Prefix))
			for i, r := range effect.Prefix {
				prefix[i] = e.deltas[r]
				e.pins[prefix[i]]++
			}
			e.running++
			e.wg.Go(func() { e.resolve(prefix, d) })
		}
	}
	if e.planner.Done() {
		e.doneOnce.Do(func() { close(e.done) })
	}
}

// timed returns a Parallel for a task of the given weight, and the time that
// all cores together spend on it.
func (e *Engine) timed(weight int) (Parallel, *time.Duration) {
	var (
		busy = new(time.Duration)
		mu   sync.Mutex
		par  = func(n int, task func(int) error) error {
			return e.parallel(n, func(i int) error {
				start := time.Now()
				err := task(i)
				mu.Lock()
				*busy += time.Since(start)
				mu.Unlock()

				return err
			})
		}
	)
	if weight < smallMerge {
		par = func(n int, task func(int) error) error {
			if err := e.acquire(); err != nil {
				return err
			}
			defer e.release()
			start := time.Now()
			defer func() { *busy = time.Since(start) }()

			return Serial(n, task)
		}
	}

	return par, busy
}

// unpin ends the use of deltas by a reader. Those that were merged in the
// meantime are removed.
func (e *Engine) unpin(deltas []*Delta) error {
	var errs []error
	e.mu.Lock()
	for _, d := range deltas {
		e.pins[d]--
		if e.pins[d] > 0 {
			continue
		}
		delete(e.pins, d)
		if e.merged[d] {
			delete(e.merged, d)
			errs = append(errs, e.cfg.Store.Remove(d))
		}
	}
	e.mu.Unlock()

	return errors.Join(errs...)
}

// resolve matches all spends of d with the coins of the ranges below it.
func (e *Engine) resolve(prefix []*Delta, d *Delta) {
	weight := d.NumSpends()
	for _, p := range prefix {
		weight += p.NumCreates()
	}
	par, busy := e.timed(weight)
	start := time.Now()
	err := cmp.Or(
		e.cfg.Store.Resolve(prefix, d, e.cfg.Match, par),
		e.unpin(prefix),
	)
	if err != nil {
		e.fail(fmt.Errorf("blocks %d to %d: %w", d.From(), d.To()-1,
			err))
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.stats.Resolves++
	e.stats.ResolveTime += *busy
	e.stats.Read += int64(weight)
	e.restUntil = time.Now().Add(restAfter * time.Since(start))
	e.tellIdle()
	e.step(Resolved{d.Range()})
	e.running--
}

// merge replaces two deltas by their merge.
func (e *Engine) merge(left, right *Delta, match Matcher) {
	par, busy := e.timed(left.NumCreates() + left.NumSpends() +
		right.NumCreates() + right.NumSpends())
	d, err := e.cfg.Store.Merge(left, right, match, par)
	if err != nil {
		e.fail(fmt.Errorf("blocks %d to %d: %w", left.From(),
			right.To()-1, err))
		return
	}

	// PinAll may have replaced the operands since the merge has started.
	e.mu.Lock()
	olds := []*Delta{left, right}
	for _, r := range []Range{left.Range(), right.Range()} {
		if d := e.deltas[r]; !slices.Contains(olds, d) {
			olds = append(olds, d)
		}
		delete(e.deltas, r)
	}
	e.deltas[d.Range()] = d
	e.stats.Merges++
	e.stats.MergeTime += *busy
	e.stats.Copied += int64(d.NumCreates() + d.NumSpends())
	for _, old := range olds {
		e.merged[old] = true
		e.pins[old]++
	}
	e.step(Ready{d.Range(), d.NumCreates() + d.NumSpends()})
	e.running--
	e.mu.Unlock()

	if err := e.unpin(olds); err != nil {
		e.fail(err)
	}
}

// parallel is the Parallel of a merge that uses every free core.
func (e *Engine) parallel(n int, task func(int) error) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()

		return len(errs) > 0
	}
	for i := range n {
		if err := e.acquire(); err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		}
		if failed() {
			break
		}
		wg.Go(func() {
			defer e.release()
			if err := task(i); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		return errs[0]
	}

	return nil
}

func (e *Engine) acquire() error {
	select {
	case <-e.done:
		return e.stopped()
	default:
	}
	select {
	case e.tokens <- struct{}{}:
		return nil
	case <-e.done:
		return e.stopped()
	}
}

func (e *Engine) release() { <-e.tokens }

// stopped is the error for work that comes after the end.
func (e *Engine) stopped() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return e.err
	}

	return ErrStopped
}

func (e *Engine) fail(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failLocked(err)
}

func (e *Engine) failLocked(err error) {
	e.doneOnce.Do(func() {
		e.err = err
		close(e.done)
	})
}
