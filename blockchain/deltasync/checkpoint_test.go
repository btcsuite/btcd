// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// The tests want as many checkpoints as possible.
func init() { checkpointShare, trustedDepth = 0, 20 }

// leakyStore is a BlockStore whose writes are lost in a crash unless Sync came
// after them. It also stores which blocks were checked, as a ChainStore does.
type leakyStore struct {
	mu               sync.Mutex
	blocks, synced   map[int32][]byte
	checked, journal map[int32]bool

	// txs has the numbers that Restored was called with.
	txs map[int32]uint32

	// released counts the blocks that were deleted.
	released int
}

func newLeakyStore() *leakyStore {
	return &leakyStore{
		blocks: make(map[int32][]byte), synced: make(map[int32][]byte),
		checked: make(map[int32]bool), journal: make(map[int32]bool),
		txs: make(map[int32]uint32),
	}
}

func (s *leakyStore) Has(height int32, hash *chainhash.Hash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := s.blocks[height]

	return raw != nil && blockHash(raw) == *hash
}

func (s *leakyStore) Put(height int32, raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blocks[height] = raw

	return nil
}

func (s *leakyStore) Get(height int32) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if raw := s.blocks[height]; raw != nil {
		return raw, nil
	}

	return nil, errors.New("no such block")
}

func (s *leakyStore) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.synced, s.journal = maps.Clone(s.blocks), maps.Clone(s.checked)

	return nil
}

func (s *leakyStore) verified(b *btcutil.Block, _ []blockchain.SpentTxOut) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checked[b.Height()] = true

	return nil
}

func (s *leakyStore) restored(height int32, txs uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checked[height] {
		return fmt.Errorf("block %d was not checked", height)
	}
	s.txs[height] = txs

	return nil
}

// release deletes some of the blocks that are not needed, for good.
func (s *leakyStore) release(done func(int32) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for h := range s.blocks {
		if done(h) && rand.IntN(2) == 0 {
			delete(s.blocks, h)
			delete(s.synced, h)
			s.released++
		}
	}

	return nil
}

// crash returns what is left of the store.
func (s *leakyStore) crash() *leakyStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	left := newLeakyStore()
	left.released = s.released
	left.synced, left.journal = maps.Clone(s.synced), s.journal
	left.blocks = maps.Clone(s.synced)
	left.checked = maps.Clone(s.journal)

	return left
}

// crasher copies the directory of a pipeline at one step of its checkpoints, the
// way a crash could leave it.
type crasher struct {
	t        *testing.T
	rng      *rand.Rand
	dir      string
	store    *leakyStore
	synced   map[string]int64
	pipeline *Pipeline

	// It happens when the step with this name comes for the last time of
	// left. The image and after are what remains.
	name  string
	left  int
	image string
	after *leakyStore
	done  chan struct{}
}

func (c *crasher) step(name string, m *manifest) {
	// Let some work happen between the steps.
	time.Sleep(time.Duration(rand.IntN(500)) * time.Microsecond)
	if name == "store" {
		// The logs are synced now, up to these sizes.
		for _, log := range m.Logs {
			c.synced[c.pipeline.windows.path(int(log.Window))] =
				log.Size
		}
	}
	if name == "manifest" {
		// A saved block comes with everything that is known about it.
		for h, txs := range m.Txs {
			if h > 0 && m.joined(int32(h)) {
				require.NotZero(c.t, txs, h)
			}
		}
	}
	if name != c.name {
		return
	}
	if c.left--; c.left != 0 {
		return
	}

	// The checkpoint waits, but blocks, matches and merges go on. The store
	// is copied last, since a real crash would hit everything at once, and a
	// later state of it has only more.
	require.NoError(c.t, filepath.WalkDir(c.dir, func(path string,
		d fs.DirEntry, err error) error {

		if err != nil || d.IsDir() {
			return ignoreMissing(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return ignoreMissing(err)
		}
		if filepath.Ext(path) == ".coins" {
			// Any part of what wasn't synced may be there.
			synced := int(c.synced[path])
			raw = raw[:synced+c.rng.IntN(len(raw)-synced+1)]
			for i := synced; i < len(raw); i++ {
				raw[i] ^= byte(c.rng.IntN(2))
			}
		}
		rel, err := filepath.Rel(c.dir, path)
		if err != nil {
			return err
		}
		to := filepath.Join(c.image, rel)
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}

		return os.WriteFile(to, raw, 0o600)
	}))
	c.after = c.store.crash()
	close(c.done)
}

func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// syncer runs pipelines over the same chain until one of them succeeds.
type syncer struct {
	t      *testing.T
	rng    *rand.Rand
	chain  *blockchain.BlockChain
	blocks []*wire.MsgBlock

	// resumed counts the pipelines that went on from a checkpoint, and
	// skipped the blocks that they didn't have to check.
	resumed, skipped int
	steps            map[string]int

	// corrupts allows a pipeline to start from scratch.
	corrupts bool

	// prunes deletes blocks on the way.
	prunes bool
}

// allSteps has the steps of a checkpoint in order.
var allSteps = []string{
	"deltas", "windows", "logs", "store", "manifest", "delete", "release",
	"done",
}

// crashPoint returns a step at which to crash and how often it comes until then.
// Without any news a checkpoint ends after the second step.
func (s *syncer) crashPoint() (string, int) {
	i := s.rng.IntN(len(allSteps))
	if i < 2 {
		return allSteps[i], 1 + s.rng.IntN(40)
	}

	return allSteps[i], 1 + s.rng.IntN(6)
}

// run validates the chain up to the tip, from what an earlier run has left. If
// the name isn't empty, it crashes when that step of a checkpoint comes for the
// n-th time, and returns what is left.
func (s *syncer) run(dir string, store *leakyStore, tip int32, name string,
	n int) (*Result, *crasher, error) {

	c := &crasher{
		t: s.t, rng: rand.New(rand.NewPCG(s.rng.Uint64(), 0)), dir: dir, store: store, name: name, left: n,
		synced: make(map[string]int64), image: s.t.TempDir(),
		done: make(chan struct{}),
	}
	cfg := DefaultConfig()
	cfg.Window, cfg.LeafWeight, cfg.SpillAt = 7, 20, 60
	cfg.Chain, cfg.Archive = s.chain, store
	cfg.Verified, cfg.Restored = store.verified, store.restored
	cfg.Dir, cfg.Tip, cfg.Workers = dir, tip, 2
	cfg.CheckpointEvery = 100 * time.Microsecond
	cfg.MaxLogs = int64(s.rng.IntN(2))
	cfg.MaxUnchecked = int64(s.rng.IntN(2))
	if s.prunes {
		cfg.Release = store.release
	}
	started := make(chan struct{})
	cfg.step = func(name string, m *manifest) {
		<-started
		c.step(name, m)
	}
	p, err := New(cfg)
	require.NoError(s.t, err)
	c.pipeline = p
	for _, log := range p.restored.Logs {
		c.synced[p.windows.path(int(log.Window))] = log.Size
	}
	close(started)
	if !s.corrupts {
		require.NoError(s.t, p.Discarded())
	}
	if len(p.restored.Deltas) > 0 {
		s.resumed++
	}
	s.skipped += int(p.verified.Load())

	stopped := func() bool {
		select {
		case <-c.done:
			return true
		default:
			return false
		}
	}
	order := s.rng.Perm(int(tip))
	slices.SortStableFunc(order, func(a, b int) int { return a/40 - b/40 })
	for _, i := range order {
		height := int32(i + 1)
		if stopped() {
			break
		}
		if p.Joined(height) {
			continue
		}
		block := btcutil.NewBlock(s.blocks[i].Copy())
		block.SetHeight(height)
		require.NoError(s.t, p.CheckBlock(height, block))
		if p.AddBlock(height, block) != nil {
			break
		}
		time.Sleep(time.Duration(s.rng.IntN(200)) * time.Microsecond)
	}
	if stopped() {
		p.Stop()
		result, _ := p.Wait()
		if result != nil {
			require.NoError(s.t, result.UTXOs.Close())
		}
		s.steps[c.name]++

		return nil, c, nil
	}
	result, err := p.Wait()
	if stopped() {
		if result != nil {
			require.NoError(s.t, result.UTXOs.Close())
		}
		s.steps[c.name]++

		return nil, c, nil
	}

	return result, nil, err
}

// crashes runs the sync with a number of crashes, between which the tip may
// grow, and then until it ends.
func (s *syncer) crashes(n int) (*Result, *leakyStore, error) {
	dir, store, tip := s.t.TempDir(), newLeakyStore(), int32(1)
	last := int32(len(s.blocks))
	for range n {
		tip = max(tip, last-int32(s.rng.IntN(20)))
		name, count := s.crashPoint()
		result, c, err := s.run(dir, store, tip, name, count)
		if err != nil {
			return nil, store, err
		}
		if c != nil {
			dir, store = c.image, c.after
			continue
		}

		// It was done before that step. The next one starts from the end.
		require.NoError(s.t, result.UTXOs.Close())
	}
	result, _, err := s.run(dir, store, last, "", 0)

	return result, store, err
}

func newSyncer(t *testing.T, rng *rand.Rand, b *branch) *syncer {
	s := &syncer{
		t: t, rng: rng, blocks: b.blocks,
		chain: newChain(t, &chaincfg.RegressionNetParams),
		steps: make(map[string]int),
	}
	for _, block := range b.blocks {
		_, err := s.chain.ProcessBlockHeader(
			&block.Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}

	return s
}

// TestResume crashes at every step of a checkpoint, again and again, and checks
// that the outcome is that of a sync without crashes, and that no block was left
// unchecked.
func TestResume(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(1, 2))
	b := (&branch{rng: rng}).mine(300)
	want := summarizeInOrder(b.blocks)
	s := newSyncer(t, rng, b)
	s.prunes = true

	// A busy machine has time for fewer checkpoints.
	released := 0
	for i := 0; i < 8 || len(s.steps) < len(allSteps) && i < 100; i++ {
		result, store, err := s.crashes(5)
		require.NoError(t, err)
		sum, err := Summarize(result.UTXOs, 2)
		require.NoError(t, err)
		require.Equal(t, want, sum)
		require.NoError(t, result.UTXOs.Close())
		require.EqualValues(t, len(b.blocks), result.Stats.Verified)
		require.Len(t, store.checked, len(b.blocks))
		released += store.released
		for h, txs := range store.txs {
			require.Len(t, b.blocks[h-1].Transactions, int(txs))
		}
	}
	t.Logf("%d resumed, %d checks saved, crashes: %v", s.resumed, s.skipped,
		s.steps)
	require.Positive(t, s.skipped)
	require.Positive(t, released)
	for _, step := range allSteps {
		require.Positive(t, s.steps[step], step)
	}
}

// TestResumeInvalid checks that a chain with an invalid block is refused, no
// matter how often the sync crashes before it gets there.
func TestResumeInvalid(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(3, 4))
	b := (&branch{rng: rng}).mine(250).spendBadly()
	s := newSyncer(t, rng, b.mine(5))
	s.prunes = true
	for range 8 {
		_, _, err := s.crashes(5)
		var rule blockchain.RuleError
		require.ErrorAs(t, err, &rule)
		require.Equal(t, blockchain.ErrScriptMalformed, rule.ErrorCode)
	}
	require.Positive(t, s.resumed)
}

// TestResumeCorrupt changes a byte in one of the files of a checkpoint. The sync
// may have to start from scratch, but it must not take a valid chain for invalid
// or miss the error.
func TestResumeCorrupt(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(5, 6))
	b := (&branch{rng: rng}).mine(200)
	want := summarizeInOrder(b.blocks)
	s := newSyncer(t, rng, b)
	s.corrupts = true
	kinds := make(map[string]int)
	for range 60 {
		tip := int32(len(b.blocks))
		name, n := s.crashPoint()
		result, c, err := s.run(
			t.TempDir(), newLeakyStore(), tip, name, n,
		)
		require.NoError(t, err)
		if c == nil {
			require.NoError(t, result.UTXOs.Close())
			continue
		}
		var files []string
		require.NoError(t, filepath.WalkDir(c.image, func(path string,
			d fs.DirEntry, err error) error {

			if err == nil && !d.IsDir() {
				files = append(files, path)
			}
			return err
		}))
		if len(files) == 0 {
			continue
		}
		path := files[rng.IntN(len(files))]
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		if len(raw) == 0 {
			continue
		}
		raw[rng.IntN(len(raw))] ^= byte(1 + rng.IntN(255))
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		kinds[filepath.Ext(path)]++

		result, _, err = s.run(c.image, c.after, tip, "", 0)
		if err != nil {
			require.ErrorIs(t, err, ErrCorrupt)
			require.NoDirExists(t, c.image)
			result, _, err = s.run(c.image, c.after, tip, "", 0)
			require.NoError(t, err)
		}
		sum, err := Summarize(result.UTXOs, 2)
		require.NoError(t, err)
		require.Equal(t, want, sum)
		require.NoError(t, result.UTXOs.Close())
	}
	t.Log(kinds)
}

// TestStop checks that a pipeline which was stopped is saved, and that the next
// one takes nothing over that doesn't fit.
func TestStop(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(7, 8))
	main := (&branch{rng: rng}).mine(200)
	s := newSyncer(t, rng, main)
	other := newSyncer(t, rng, main.fork(1).mine(200))
	dir, store := t.TempDir(), newLeakyStore()
	cfg := DefaultConfig()
	cfg.Window, cfg.LeafWeight, cfg.SpillAt = 7, 20, 60
	cfg.Chain, cfg.Archive, cfg.Dir = s.chain, store, dir
	cfg.Tip, cfg.Workers, cfg.CheckpointEvery = 200, 2, time.Hour

	stop := func(cfg Config, add int) (*Pipeline, *manifest) {
		p, err := New(cfg)
		require.NoError(t, err)
		for i := range add {
			if !p.Joined(int32(i + 1)) {
				block := btcutil.NewBlock(main.blocks[i].Copy())
				require.NoError(t, p.AddBlock(int32(i+1), block))
			}
		}

		// There is nothing to save before a delta is on disk.
		for saved := false; add > 0 && !saved; {
			time.Sleep(time.Millisecond)
			pinned := p.engine.Pin()
			saved = len(pinned) > 0
			require.NoError(t, p.engine.Unpin(pinned))
		}
		p.Stop()
		_, err = p.Wait()
		require.ErrorIs(t, err, coindelta.ErrStopped)
		m, err := readManifest(dir)
		require.NoError(t, err)

		return p, m
	}
	_, m := stop(cfg, 190)
	require.NotEmpty(t, m.Deltas)
	tip, joined := SavedTip(dir)
	require.EqualValues(t, 200, tip)
	require.False(t, joined)

	// No block was added, so the same ones are still there. The deltas may
	// have been merged.
	p, again := stop(cfg, 0)
	require.NoError(t, p.Discarded())
	for h := range int32(201) {
		require.True(t, !m.joined(h) || again.joined(h))
	}
	m = again

	// A lower tip is in the middle of the deltas.
	saved := t.TempDir()
	require.NoError(t, os.CopyFS(saved, os.DirFS(dir)))
	for name, change := range map[string]func(*Config){
		"tip":     func(c *Config) { c.Tip = m.Top - 1 },
		"window":  func(c *Config) { c.Window = 8 },
		"scripts": func(c *Config) { c.SkipScripts = true },
		"assumed": func(c *Config) {
			hash := main.blocks[20].BlockHash()
			c.AssumeValid = &hash
		},
		"chain":  func(c *Config) { c.Chain = other.chain },
		"blocks": func(c *Config) { c.Archive = newLeakyStore() },
	} {
		require.NoError(t, os.RemoveAll(dir))
		require.NoError(t, os.CopyFS(dir, os.DirFS(saved)))
		changed := cfg
		change(&changed)
		p, _ := stop(changed, 0)
		require.ErrorIs(t, p.Discarded(), errUnusable, name)
		require.Zero(t, p.Stats().Joined)
	}
	require.True(t, slices.IsSortedFunc(m.Deltas, func(a, b coindelta.Range) int {
		return int(a.From - b.From)
	}))
}
