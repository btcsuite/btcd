// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// shardBits is the number of leading hash bits that pick a shard. A
	// shard is what a merge works on, so more of them make the largest merge
	// shorter, and its temporary files and memory smaller.
	shardBits = 4
	numShards = 1 << shardBits

	locSize = 8 + 4
)

var (
	// ErrMissingCoin is returned when a block spends a coin that the store
	// doesn't have. Callers look up coins first, so this is a bug or a
	// damaged store.
	ErrMissingCoin = errors.New("spent coin is not in the store")

	// ErrBuried is returned by Disconnect when the newest block is no longer
	// in memory. Undo removes it.
	ErrBuried = errors.New("block is no longer in memory")

	// ErrOrder is returned for a block that doesn't follow the tip.
	ErrOrder = errors.New("block doesn't follow the tip")

	// ErrClosed is returned after Close.
	ErrClosed = errors.New("coin store is closed")

	// ErrExists is returned when a new store would replace another.
	ErrExists = errors.New("coin store exists already")
)

func shardOf(hash uint64) int { return int(hash >> (64 - shardBits)) }

func compareOutpoints(a, b *wire.OutPoint) int {
	return cmp.Or(bytes.Compare(a.Hash[:], b.Hash[:]),
		cmp.Compare(a.Index, b.Index))
}

// Loc is where a lookup found a coin. It saves a second lookup once the coin is
// spent, and is only a hint: it may be out of date, or empty.
type Loc struct {
	run uint64
	pos uint32
}

// Coin is the result of a lookup. The value must not be modified.
type Coin struct {
	Found bool
	Value []byte
	Loc   Loc
}

// Spend is a coin that a block spends.
type Spend struct {
	Outpoint wire.OutPoint
	Loc      Loc
}

// Create is a coin that a block creates. The store doesn't look into the value.
type Create struct {
	Outpoint wire.OutPoint
	Value    []byte
}

// Block is what a block does to the set of coins. Coins that it creates and
// spends itself are left out. All spends come before all creates, so a coin that
// the block overwrites is in both.
type Block struct {
	Height     int32
	Hash, Prev chainhash.Hash
	Spends     []Spend
	Creates    []Create
}

// Options configures a Store.
type Options struct {
	Policy Policy

	// Readers is the number of goroutines that read pages for one lookup.
	Readers int

	// Workers is the number of merges that run at the same time.
	Workers int

	// BeforeBury is called before blocks leave memory for the disk. When it
	// returns, the caller must have those blocks on disk in a way that
	// survives a crash. Otherwise the store could be ahead of the chain after
	// one, with no way back. It is called from another goroutine, with no
	// lock held, while Connect, Disconnect, Undo and Flush may wait for it.
	// It may be nil.
	BeforeBury func() error
}

// DefaultOptions returns the options that a node should use.
func DefaultOptions() Options {
	return Options{
		Policy: DefaultPolicy(), Readers: 16,
		Workers: max(1, runtime.GOMAXPROCS(0)/4),
	}
}

// Store is a set of coins that follows a chain of blocks.
//
// The newest blocks are in memory only. The caller has them on disk anyway, and
// connects those after Buried again when it opens the store. So connecting a
// block never writes anything, and a normal reorganization doesn't either.
type Store struct {
	fs   fileSystem
	salt coindelta.Salt
	opts Options

	// mu guards the fields below. It is never held during I/O.
	mu      sync.RWMutex
	changed *sync.Cond
	core    *Core
	window  window
	base    *base
	fail    error
	closed  bool

	// commitMu is held while a new base is made durable. It guards
	// the fields below.
	commitMu   sync.Mutex
	spentFiles []uint64
	spentBytes int

	nextID  atomic.Uint64
	closing atomic.Bool
	workers chan struct{}
	wg      sync.WaitGroup
	stats   counters
}

type counters struct {
	bury, merge, spent atomic.Int64
	merges, commits    atomic.Int64
}

// New makes an empty store in a directory, for a chain whose first block is
// not part of the set.
func New(dir string, genesis chainhash.Hash, opts Options) (*Store, error) {
	l, err := NewLoader(dir)
	if err != nil {
		return nil, err
	}
	if err := l.Finish(0, genesis); err != nil {
		return nil, err
	}

	return Open(dir, opts)
}

// Remove deletes the store in a directory, which no one may have open. It does
// nothing if there is none.
func Remove(dir string) error {
	fs := osDir(dir)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	// Without a manifest, the rest is only garbage.
	err := fs.Remove(manifestName)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := fs.SyncDir(); err != nil {
		return err
	}

	return removeUnnamed(fs, &manifest{})
}

func newSalt() (coindelta.Salt, error) {
	var b [16]byte
	_, err := rand.Read(b[:])

	return coindelta.Salt{
		binary.LittleEndian.Uint64(b[:]),
		binary.LittleEndian.Uint64(b[8:]),
	}, err
}

// Open opens the store in a directory. The caller must then connect the blocks
// that follow Buried.
func Open(dir string, opts Options) (*Store, error) {
	return open(osDir(dir), opts)
}

func open(fs fileSystem, opts Options) (*Store, error) {
	raw, err := readFile(fs, manifestName)
	if err != nil {
		return nil, err
	}
	m, err := decodeManifest(raw)
	if err != nil {
		return nil, err
	}
	if err := removeUnnamed(fs, m); err != nil {
		return nil, err
	}

	s := &Store{
		fs: fs, salt: m.salt, opts: opts,
		core:    NewCore(opts.Policy, numShards),
		workers: make(chan struct{}, max(opts.Workers, 1)),
	}
	s.changed = sync.NewCond(&s.mu)
	s.nextID.Store(m.nextID)
	if err := s.load(m); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for shard := range s.base.shards {
		s.step(Changed{shard, runInfos(s.base.shards[shard])})
	}

	return s, nil
}

// OpenSnapshot returns the coins of a store that no one is using, after the block
// that Buried would return. Unlike Open, it changes nothing in the directory: it
// neither cleans up nor merges. ForEach will use the given number of goroutines.
// Release closes the files.
func OpenSnapshot(dir string, workers int) (*Snapshot, error) {
	fs := osDir(dir)
	raw, err := readFile(fs, manifestName)
	if err != nil {
		return nil, err
	}
	m, err := decodeManifest(raw)
	if err != nil {
		return nil, err
	}
	opts := DefaultOptions()
	opts.Workers = max(workers, 1)
	s := &Store{fs: fs, salt: m.salt, opts: opts}
	if err := s.load(m); err != nil {
		return nil, err
	}

	// The only reference to the base goes to the snapshot.
	return &Snapshot{store: s, base: s.base}, nil
}

// removeUnnamed deletes files that a crash has left behind: those of a commit
// that didn't happen, and those that one before it had replaced.
func removeUnnamed(fs fileSystem, m *manifest) error {
	keep := map[string]bool{manifestName: true}
	for _, r := range m.runs {
		keep[runName(r.file)] = true
	}
	for _, id := range m.spent {
		keep[spentName(id)] = true
	}
	names, err := fs.List()
	if err != nil {
		return err
	}
	for _, name := range names {
		ours := strings.HasSuffix(name, ".coins") ||
			strings.HasSuffix(name, ".spent") ||
			strings.HasSuffix(name, partSuffix) ||
			name == manifestName+".new"
		if !ours || keep[name] {
			continue
		}
		if err := fs.Remove(name); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) load(m *manifest) (err error) {
	b := &base{
		height: m.height, hash: m.hash,
		shards: make([][]runRef, numShards),
	}
	files := make(map[uint64]*segFile)
	defer func() {
		if err != nil {
			for _, f := range files {
				_ = f.f.Close()
			}
		}
	}()

	// Reading the indexes is most of the work, so do it in parallel.
	runs := make([]*run, len(m.runs))
	var (
		wg    sync.WaitGroup
		errs  = make([]error, len(m.runs))
		limit = make(chan struct{}, 8)
	)
	for i, e := range m.runs {
		if e.shard >= numShards {
			return ErrCorrupt
		}
		file := files[e.file]
		if file == nil {
			name := runName(e.file)
			size, err := s.fs.Size(name)
			if err != nil {
				return err
			}
			f, err := s.fs.Open(name)
			if err != nil {
				return err
			}
			file = &segFile{
				id: e.file, fs: s.fs, f: f, name: name,
				size: size,
			}
			files[e.file] = file
		}
		file.refs.Add(1)
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			runs[i], errs[i] = openRun(file, e)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}

	bitmaps := make(map[uint64]bitmap, len(runs))
	for _, r := range runs {
		bitmaps[r.id] = newBitmap(r.n)
	}
	for _, id := range m.spent {
		raw, err := readFile(s.fs, spentName(id))
		if err != nil {
			return err
		}
		if err := applySpent(raw, bitmaps); err != nil {
			return fmt.Errorf("%s: %w", spentName(id), err)
		}
		s.spentBytes += len(raw)
	}
	s.spentFiles = m.spent
	for _, r := range runs {
		bits := bitmaps[r.id]
		b.shards[r.shard] = append(
			b.shards[r.shard], runRef{r, bits, bits.count()},
		)
	}
	s.base = b.acquire()

	return nil
}

func runInfos(runs []runRef) []RunInfo {
	infos := make([]RunInfo, len(runs))
	for i, r := range runs {
		infos[i] = RunInfo{r.id, r.n, r.dead}
	}

	return infos
}

// Snapshot returns the current set of coins.
func (s *Store) Snapshot() (*Snapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}

	return &Snapshot{
		store: s, window: s.window, base: s.base.acquire(),
	}, nil
}

// Fetch looks up coins in the current set. See Snapshot.Fetch.
func (s *Store) Fetch(ops []wire.OutPoint, coins []Coin) error {
	snap, err := s.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Release()

	return snap.Fetch(ops, coins)
}

// Tip returns the newest block of the store.
func (s *Store) Tip() (int32, chainhash.Hash) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.tip()
}

func (s *Store) tip() (int32, chainhash.Hash) {
	if tip := s.window.tip(); tip != nil {
		return tip.height, tip.hash
	}

	return s.base.height, s.base.hash
}

// Buried returns the block that a crash would take the store back to.
func (s *Store) Buried() (int32, chainhash.Hash) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.base.height, s.base.hash
}

// Connect adds a block. It does no I/O, but waits if the disk can't keep up and
// too many blocks are in memory.
func (s *Store) Connect(b *Block) error {
	if len(b.Spends)+len(b.Creates) > maxEvents {
		return fmt.Errorf("block %d is too large", b.Height)
	}
	m := newMemBlock(b, s.salt)

	s.mu.Lock()
	defer s.mu.Unlock()
	for s.usable() == nil && s.core.Full() {
		s.changed.Wait()
	}
	if err := s.usable(); err != nil {
		return err
	}
	if height, hash := s.tip(); b.Height != height+1 || b.Prev != hash {
		return fmt.Errorf("%w: %d after %d", ErrOrder, b.Height, height)
	}
	s.step(Connected{m.bytes()}, m)

	return nil
}

// Disconnect removes the newest block. It returns ErrBuried if it has left
// memory, or is about to.
func (s *Store) Disconnect() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.usable() == nil && len(s.window) > 0 && !s.core.CanPop() {
		s.changed.Wait()
	}
	if err := s.usable(); err != nil {
		return err
	}
	if len(s.window) == 0 {
		return ErrBuried
	}
	s.step(Disconnected{s.window.tip().bytes()})

	return nil
}

func (s *Store) usable() error {
	if s.closed {
		return ErrClosed
	}

	return s.fail
}

// Undo removes the newest block after Disconnect has returned ErrBuried. The
// block to pass is the inverse: its height and hashes are those of the block to
// remove, its spends are the coins that the block had created, and its creates
// are those that it had spent, which the caller's undo data has. It is durable
// when Undo returns.
func (s *Store) Undo(b *Block) error {
	s.mu.RLock()
	height, hash := s.tip()
	inMemory, err := len(s.window) > 0, s.usable()
	s.mu.RUnlock()
	switch {
	case err != nil:
		return err

	case inMemory || height != b.Height || hash != b.Hash:
		return ErrOrder
	}

	n := netOf([]*memBlock{newMemBlock(b, s.salt)})

	return s.apply(&n, b.Height-1, b.Prev, nil)
}

// Flush buries all blocks and returns when they are durable. A node doesn't need
// it, not even before it stops.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	height, _ := s.tip()
	s.step(Drain{})
	for s.usable() == nil && s.base.height < height {
		s.changed.Wait()
	}

	return s.usable()
}

// Settle waits until no merge is under way.
func (s *Store) Settle() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.usable() == nil && (s.core.Merging() || s.core.burying) {
		s.changed.Wait()
	}

	return s.usable()
}

// Close stops all work in the background. Merges are given up, since they can
// start again at any time.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.closing.Store(true)
	s.changed.Broadcast()
	s.mu.Unlock()
	s.wg.Wait()
	s.base.release()

	return s.fail
}

// step runs the core and its effects. The caller holds mu. Block is the one of a
// Connected event.
func (s *Store) step(event Event, block ...*memBlock) {
	for _, effect := range s.core.Step(event) {
		switch e := effect.(type) {
		case PushEffect:
			s.window = s.window.push(block[0], e.NewChunk)

		case PopEffect:
			s.window = s.window.pop()

		case BuryEffect:
			c := s.window[0]
			s.background(func() error { return s.bury(c) })

		case MergeEffect:
			s.background(func() error {
				s.workers <- struct{}{}
				defer func() { <-s.workers }()

				return s.merge(e)
			})
		}
	}
	s.changed.Broadcast()
}

// background starts a task. An error makes the store unusable, because memory
// and disk may no longer fit together. The caller holds mu.
func (s *Store) background(task func() error) {
	if s.closed {
		return
	}
	s.wg.Go(func() {
		if err := task(); err != nil && !errors.Is(err, ErrClosed) {
			s.mu.Lock()
			s.fail = cmp.Or(s.fail, err)
			s.changed.Broadcast()
			s.mu.Unlock()
		}
	})
}

// bury writes the coins of a chunk that are still unspent at its end, and marks
// the older ones that it spends.
func (s *Store) bury(c chunk) error {
	if s.opts.BeforeBury != nil {
		if err := s.opts.BeforeBury(); err != nil {
			return err
		}
	}
	blocks := c.all()
	last := blocks[len(blocks)-1]
	n := netOf(blocks)

	return s.apply(&n, last.height, last.hash, func() {
		s.window = slices.Clone(s.window[1:])
		s.step(Buried{})
	})
}

// apply commits a change to the coins on disk. Then is called with mu held, at
// the moment when readers begin to see the new base.
func (s *Store) apply(n *net, height int32, hash chainhash.Hash,
	then func()) error {

	// Everything slow happens before the lock is taken.
	created, err := s.writeCreates(n.creates)
	if err != nil {
		return err
	}

	return s.swap(created, n.spends, height, hash, then)
}

// swap commits a base with new runs, which are written already, and with coins
// marked as spent.
func (s *Store) swap(created []*run, spends []Spend, height int32,
	hash chainhash.Hash, then func()) error {

	abort := func(err error) error {
		for i, r := range created {
			if i == 0 || r.file != created[i-1].file {
				r.file.discard()
			}
		}

		return err
	}
	snap, err := s.Snapshot()
	if err != nil {
		return abort(err)
	}
	defer snap.Release()
	if err := s.locate(snap.base, spends); err != nil {
		return abort(err)
	}

	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if err := s.usableNow(); err != nil {
		return abort(err)
	}

	// Merges may have moved some of the coins meanwhile. Only a commit
	// changes the base, so this one is the last word.
	old := s.base
	if err := s.locate(old, spends); err != nil {
		return abort(err)
	}
	next := &base{
		height: height, hash: hash, shards: slices.Clone(old.shards),
	}
	records := markSpent(next, spends)
	for _, r := range created {
		next.shards[r.shard] = append(
			[]runRef{{r, newBitmap(r.n), 0}}, next.shards[r.shard]...,
		)
	}
	if err := s.commit(next, records); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.install(next)
	if then != nil {
		then()
	}
	for shard := range next.shards {
		s.step(Changed{shard, runInfos(next.shards[shard])})
	}

	return nil
}

func (s *Store) usableNow() error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.usable()
}

// install makes a durable base the current one. The caller holds both locks.
func (s *Store) install(next *base) {
	old := s.base
	used := make(map[*segFile]bool)
	next.each(func(r *runRef) {
		used[r.file] = true
		r.file.refs.Add(1)
	})
	old.each(func(r *runRef) {
		if !used[r.file] {
			r.file.obsolete.Store(true)
		}
	})
	s.base = next.acquire()
	old.release()
}

// writeCreates writes coins that are sorted by hash into a file with one run a
// shard.
func (s *Store) writeCreates(creates []netCreate) ([]*run, error) {
	if len(creates) == 0 {
		return nil, nil
	}
	id := s.nextID.Add(1)
	w, err := newSegWriter(s.fs, id)
	if err != nil {
		return nil, err
	}
	var runs []*run
	for i := 0; i < len(creates); {
		shard, end := shardOf(creates[i].hash), i
		for end < len(creates) && shardOf(creates[end].hash) == shard {
			end++
		}
		rw := w.begin(s.nextID.Add(1), shard, uint32(end-i))
		for ; i < end; i++ {
			c := &creates[i]
			if err := rw.add(c.hash, &c.op, c.value); err != nil {
				w.abort()
				return nil, err
			}
		}
		r, err := rw.finish()
		if err != nil {
			w.abort()
			return nil, err
		}
		runs = append(runs, r)
	}
	if err := w.finish(); err != nil {
		w.abort()
		return nil, err
	}
	s.stats.bury.Add(w.off)

	return runs, nil
}

// locate makes sure that every spend knows where its coin is in a base.
func (s *Store) locate(b *base, spends []Spend) error {
	refs := make(map[uint64]*runRef)
	b.each(func(r *runRef) { refs[r.id] = r })
	var (
		ops  []wire.OutPoint
		lost []int
	)
	for i := range spends {
		loc := spends[i].Loc
		r := refs[loc.run]
		if r == nil || loc.pos >= r.n || r.spent.has(loc.pos) {
			ops = append(ops, spends[i].Outpoint)
			lost = append(lost, i)
		}
	}
	coins := make([]Coin, len(ops))
	on := Snapshot{store: s, base: b}
	if err := on.Fetch(ops, coins); err != nil {
		return err
	}
	for i, at := range lost {
		if !coins[i].Found {
			return fmt.Errorf("%w: %v", ErrMissingCoin, ops[i])
		}
		spends[at].Loc = coins[i].Loc
	}

	return nil
}

// markSpent sets the bits of spends in a base that isn't in use yet. Bitmaps are
// copied before they are changed, since older bases share them.
func markSpent(b *base, spends []Spend) []spentRecord {
	byRun := make(map[uint64][]uint32)
	for i := range spends {
		loc := spends[i].Loc
		byRun[loc.run] = append(byRun[loc.run], loc.pos)
	}
	var records []spentRecord
	for shard, runs := range b.shards {
		runs = slices.Clone(runs)
		b.shards[shard] = runs
		for i := range runs {
			positions := byRun[runs[i].id]
			if len(positions) == 0 {
				continue
			}
			runs[i].spent = slices.Clone(runs[i].spent)
			for _, p := range positions {
				runs[i].spent.set(p)
			}
			runs[i].dead += uint32(len(positions))
			records = append(records, spentRecord{
				run: runs[i].id, positions: positions,
			})
		}
	}

	return records
}

// commit makes a base durable. Records has what it marks as spent beyond the
// current one. The caller holds commitMu.
//
// After an error nobody knows which of the two manifests a restart will find. So
// the store can't go on, and the files of both must stay.
func (s *Store) commit(next *base, records []spentRecord) error {
	err := s.tryCommit(next, records)
	if err != nil {
		s.mu.Lock()
		s.fail = cmp.Or(s.fail, err)
		s.changed.Broadcast()
		s.mu.Unlock()
	}

	return err
}

func (s *Store) tryCommit(next *base, records []spentRecord) error {
	files, size := s.spentFiles, s.spentBytes
	full := 0
	next.each(func(r *runRef) { full += 8 * len(r.spent) })

	// Once the lists of positions have grown larger than the bitmaps, the
	// bitmaps take their place.
	replaced := size > full+s.opts.Policy.MaxSpent
	if replaced {
		files, size, records = nil, 0, nil
		next.each(func(r *runRef) {
			if r.dead > 0 {
				records = append(records, spentRecord{
					run: r.id, bits: r.spent,
				})
			}
		})
	}
	if len(records) > 0 {
		id := s.nextID.Add(1)
		raw := encodeSpent(records)
		if err := writeFile(s.fs, spentName(id), raw); err != nil {
			return err
		}
		files = append(slices.Clip(files), id)
		size += len(raw)
		s.stats.spent.Add(int64(len(raw)))
	}

	m := &manifest{
		salt: s.salt, height: next.height, hash: next.hash,
		nextID: s.nextID.Load() + 1, spent: files,
	}
	next.each(func(r *runRef) {
		m.runs = append(m.runs, runEntry{
			id: r.id, shard: r.shard, file: r.file.id, off: r.off,
			n: r.n, pages: uint32(len(r.first)),
		})
	})
	if err := m.commit(s.fs); err != nil {
		return err
	}
	if replaced {
		for _, id := range s.spentFiles {
			_ = s.fs.Remove(spentName(id))
		}
	}
	s.spentFiles, s.spentBytes = files, size
	s.stats.commits.Add(1)

	return nil
}

// Stats describes a store.
type Stats struct {
	Height       int32
	Coins, Spent uint64
	Runs         int
	MostRuns     int // in one shard
	Blocks       int // in memory

	// DiskBytes is the size of the files, IndexBytes that of the indexes
	// and bitmaps in memory, and WindowBytes that of the blocks in memory.
	DiskBytes, IndexBytes, WindowBytes int64

	// These count what was written since the store was opened.
	BuryBytes, MergeBytes, SpentBytes int64
	Merges, Commits                   int64
}

// Stats returns the current numbers.
func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Stats{
		Height: s.base.height, Blocks: s.core.Blocks(),
		BuryBytes:  s.stats.bury.Load(),
		MergeBytes: s.stats.merge.Load(),
		SpentBytes: s.stats.spent.Load(),
		Merges:     s.stats.merges.Load(),
		Commits:    s.stats.commits.Load(),
	}
	files := make(map[*segFile]bool)
	for _, runs := range s.base.shards {
		st.Runs += len(runs)
		st.MostRuns = max(st.MostRuns, len(runs))
	}
	s.base.each(func(r *runRef) {
		st.Coins += uint64(r.n - r.dead)
		st.Spent += uint64(r.dead)
		st.IndexBytes += int64(r.idx.size() + 4*len(r.first) +
			8*len(r.spent))
		if !files[r.file] {
			files[r.file] = true
			st.DiskBytes += r.file.size
		}
	})
	for _, c := range s.window {
		st.WindowBytes += int64(c.bytes)
	}

	return st
}
