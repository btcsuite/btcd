// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
)

// checkpointShare bounds the time that checkpoints take: after one of them, the
// next comes no sooner than after this many times as long.
//
// It is a variable for tests.
var checkpointShare = 20

// releaseShare takes its place if checkpoints release blocks, since these pile up
// in between.
const releaseShare = 2

// checkpoints is the state of the goroutine that saves the progress.
type checkpoints struct {
	wg sync.WaitGroup

	// last is the manifest on disk, and pinned holds its deltas.
	last   *manifest
	pinned []*coindelta.Delta

	// dropped has the windows whose logs were deleted.
	dropped map[int32]bool
}

// Resumable returns whether the files of a pipeline that has failed are of use to
// the next one. That is so if it was stopped, or if the disk or the database had
// a problem. Anything else would only happen again, or comes from files that are
// not what they should be. Starting from scratch is always safe.
func Resumable(err error) bool {
	if errors.Is(err, ErrCorrupt) || errors.Is(err, coindelta.ErrCorrupt) {
		return false
	}
	var (
		pathErr *fs.PathError
		linkErr *os.LinkError
		errno   syscall.Errno
		dbErr   database.Error
	)

	return errors.Is(err, coindelta.ErrStopped) ||
		errors.As(err, &pathErr) || errors.As(err, &linkErr) ||
		errors.As(err, &errno) || errors.As(err, &dbErr)
}

// errUnusable is returned for a manifest that a pipeline can't go on from.
var errUnusable = errors.New("can't go on from the last checkpoint")

// findManifest returns the manifest that a pipeline can go on from, or nil if
// there is none.
func findManifest(cfg *Config, rules manifestRules) (*manifest, error) {
	m, err := readManifest(cfg.Dir)
	if err != nil || m == nil {
		return nil, err
	}
	err = m.usable(rules, cfg.Tip, cfg.Chain.HeaderHashByHeight)
	if err == nil && cfg.Base != nil && m.Salt != cfg.Base.Salt() {
		err = errors.New("the coins are sorted differently now")
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnusable, err)
	}

	// The blocks were synced before the manifest was written. If one isn't
	// there, and was not released, somebody has deleted it.
	released := func(int32) bool { return false }
	if cfg.Release != nil {
		released = m.released(cfg.Chain.ChainParams().BIP0034Height)
	}
	for h := int32(1); h <= m.Top; h++ {
		if m.Txs[h] == 0 || released(h) {
			continue
		}
		hash, err := cfg.Chain.HeaderHashByHeight(h)
		if err != nil {
			return nil, err
		}
		if !cfg.Archive.Has(h, hash) {
			return nil, fmt.Errorf("%w: the block at height %d is "+
				"not stored", errUnusable, h)
		}
	}

	return m, nil
}

// restore takes over the files that the manifest names, and deletes all others.
// It returns the windows that are complete already, and the deltas, which it has
// checked. These are returned even with an error.
func (p *Pipeline) restore(store *coindelta.Store,
	m *manifest) ([]int, []*coindelta.Delta, error) {

	keep := map[string]bool{
		p.windows.dir: true, store.Dir: true,
		filepath.Join(p.cfg.Dir, manifestName): true,
	}
	for _, log := range m.Logs {
		keep[p.windows.path(int(log.Window))] = true
	}
	var deltas []*coindelta.Delta
	for _, r := range m.Deltas {
		d, err := store.Open(r)
		if errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		if err != nil {
			return nil, deltas, err
		}
		deltas = append(deltas, d)
		keep[d.Path()] = true
	}
	for _, dir := range []string{p.cfg.Dir, p.windows.dir, store.Dir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, deltas, err
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if keep[path] {
				continue
			}
			if err := os.RemoveAll(path); err != nil {
				return nil, deltas, err
			}
		}
	}

	open, err := p.openSpends(deltas)
	if err != nil {
		return nil, deltas, err
	}
	complete, err := p.windows.restore(m, m.joined, open)
	if err != nil {
		return nil, deltas, err
	}
	if err := p.coinBases.restore(m.CoinBases); err != nil {
		return nil, deltas, err
	}
	copy(p.txs, m.Txs)
	for _, r := range m.Deltas {
		p.assembler.skip(leaf{r.From, r.To})

		// The genesis block was not added.
		p.joined.Add(int64(r.To - max(r.From, 1)))
	}
	for _, i := range m.Checked {
		from, to := p.windows.bounds(int(i))
		p.verified.Add(int64(to - from))
		for h := from; h < to && p.cfg.Restored != nil; h++ {
			if err := p.cfg.Restored(h, m.Txs[h]); err != nil {
				return nil, deltas, err
			}
		}
	}

	p.checkpoints.last = m

	return complete, deltas, nil
}

// openSpends returns the number of spends that are left in the deltas for each
// window. This reads all of the files, which also checks them.
func (p *Pipeline) openSpends(deltas []*coindelta.Delta) ([]int64, error) {
	var (
		open = make([]atomic.Int64, len(p.windows.all))
		wg   sync.WaitGroup
		next atomic.Int64
		errs = make([]error, p.cfg.Workers)
	)
	for w := range errs {
		wg.Go(func() {
			for errs[w] == nil {
				i := int(next.Add(1) - 1)
				if i >= len(deltas)*coindelta.NumShards {
					return
				}
				d := deltas[i/coindelta.NumShards]
				i %= coindelta.NumShards
				errs[w] = d.ForEachCoinIn(i, func(wire.OutPoint,
					coindelta.Coin) error {

					return nil
				})
				if errs[w] != nil {
					return
				}
				errs[w] = d.ForEachSpendIn(i,
					func(_ wire.OutPoint,
						by coindelta.Spender) error {

						if by.Height < d.From() ||
							by.Height >= d.To() {

							return ErrCorrupt
						}
						open[p.windows.index(by.Height)].
							Add(1)

						return nil
					})
			}
		})
	}
	wg.Wait()
	counts := make([]int64, len(open))
	for i := range open {
		counts[i] = open[i].Load()
	}

	return counts, errors.Join(errs...)
}

// Joined returns whether the block at a height was joined by an earlier pipeline,
// so that it must not be added.
func (p *Pipeline) Joined(height int32) bool { return p.restored.joined(height) }

// Discarded returns why the pipeline has not gone on from the checkpoint that it
// found, or nil if it did or found none.
func (p *Pipeline) Discarded() error { return p.discarded }

// blockChecked is called for a block that has passed all checks.
func (p *Pipeline) blockChecked(height int32) error {
	i, last := p.windows.blockChecked(height)
	if !last || p.cfg.CheckpointEvery > 0 {
		return nil
	}

	return p.windows.drop(i)
}

// startCheckpoints saves the progress until the pipeline ends.
func (p *Pipeline) startCheckpoints() {
	p.checkpoints.dropped = make(map[int32]bool)
	for _, i := range p.restored.Checked {
		p.checkpoints.dropped[i] = true
	}
	if p.cfg.CheckpointEvery == 0 {
		return
	}

	p.checkpoints.wg.Go(func() {
		wait, share := p.cfg.CheckpointEvery, checkpointShare
		if p.cfg.Release != nil {
			share = min(share, releaseShare)
		}
		for {
			select {
			case <-time.After(wait):
			case <-p.failed:
				return
			}
			start := time.Now()
			if err := p.checkpoint(); err != nil {
				p.fail(fmt.Errorf("checkpoint: %w", err))
				return
			}
			wait = max(p.cfg.CheckpointEvery,
				time.Duration(share)*time.Since(start))
		}
	})
}

// pinDeltas returns the deltas for a checkpoint. A small one in memory may cover a
// long range of early blocks, and these can only be released with it.
func (p *Pipeline) pinDeltas() ([]*coindelta.Delta, error) {
	if p.cfg.Release != nil {
		return p.engine.PinAll()
	}

	return p.engine.Pin(), nil
}

// checkpoint saves the progress, while everything else goes on. The order of the
// steps matters. It is that of Order in formal/tla/resume, and each of them is
// done when the next one starts.
func (p *Pipeline) checkpoint() error {
	c := &p.checkpoints
	step := p.cfg.step
	if step == nil {
		step = func(string, *manifest) {}
	}

	// The matches of the deltas must be in the logs before these are synced,
	// and the blocks of the deltas and windows in the archive.
	step("deltas", nil)
	pinned, err := p.pinDeltas()
	if err != nil {
		return err
	}
	step("windows", nil)
	checked := p.windows.checked()
	m := &manifest{
		Rules: p.rules,
		Tip:   p.cfg.Tip, Salt: p.salt, Checked: checked,
	}
	for _, d := range pinned {
		m.Deltas = append(m.Deltas, d.Range())
	}
	if c.last != nil && slices.Equal(m.Deltas, c.last.Deltas) &&
		slices.Equal(m.Checked, c.last.Checked) {

		return p.engine.Unpin(pinned)
	}
	for _, r := range m.Deltas {
		m.Top = max(m.Top, r.To-1)
	}
	for _, i := range checked {
		_, to := p.windows.bounds(int(i))
		m.Top = max(m.Top, to-1)
	}
	hash, err := p.cfg.Chain.HeaderHashByHeight(m.Top)
	if err != nil {
		return err
	}
	m.TopHash = *hash
	if p.cfg.Release != nil {
		// These blocks may be gone later.
		err := p.coinBases.settle(m.checked(), p.coinBaseID)
		if err != nil {
			return err
		}
	}
	m.CoinBases = p.coinBases.save(m.joined)
	m.Txs = make([]uint32, m.Top+1)
	p.mu.Lock()
	for _, r := range m.Deltas {
		copy(m.Txs[r.From:r.To], p.txs[r.From:r.To])
	}
	for _, i := range checked {
		from, to := p.windows.bounds(int(i))
		copy(m.Txs[from:to], p.txs[from:to])
	}
	p.mu.Unlock()

	step("logs", m)
	if m.Logs, err = p.windows.sync(checked); err != nil {
		return err
	}
	step("store", m)
	if err := p.cfg.Archive.Sync(); err != nil {
		return err
	}
	step("manifest", m)
	if err := m.write(p.cfg.Dir); err != nil {
		return err
	}

	// Nothing needs the files any more that only the old manifest names.
	step("delete", m)
	old := c.pinned
	c.last, c.pinned = m, pinned
	if err := p.engine.Unpin(old); err != nil {
		return err
	}
	for _, i := range checked {
		if c.dropped[i] {
			continue
		}
		c.dropped[i] = true
		if err := p.windows.drop(int(i)); err != nil {
			return err
		}
	}
	step("release", m)
	if p.cfg.Release != nil {
		err := p.cfg.Release(m.released(
			p.cfg.Chain.ChainParams().BIP0034Height,
		))
		if err != nil {
			return err
		}
	}
	step("done", m)

	return nil
}
