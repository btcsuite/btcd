// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/chainhash/v2"
)

// syncEvery is how much is written to a file before it waits for the disk, so that
// the system never has a large backlog that a lookup would have to wait behind.
const syncEvery = 16 << 20

var (
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("transaction index is closed")

	// ErrOrder is returned for a block that doesn't follow the tip.
	ErrOrder = errors.New("block doesn't follow the tip of the index")
)

// segFile is the file of a run.
type segFile struct {
	fs   fileSystem
	f    file
	name string

	// refs counts the bases that have the run, and the merges that read it.
	refs atomic.Int64

	// obsolete is whether the durable manifest no longer names the file.
	obsolete atomic.Bool
}

func (s *segFile) read(off int64, n int, buf []byte) ([]byte, error) {
	if cap(buf) < n {
		buf = make([]byte, n)
	}
	buf = buf[:n]
	if got, err := s.f.ReadAt(buf, off); got < n {
		return nil, fmt.Errorf("%s: %w", s.name, err)
	}

	return buf, nil
}

func (s *segFile) checked() bool { return false }

// release drops a reference. The last one closes the file, and deletes it if
// nothing will ever need it again.
func (s *segFile) release() {
	if s.refs.Add(-1) > 0 {
		return
	}
	_ = s.f.Close()
	if s.obsolete.Load() {
		_ = s.fs.Remove(s.name)
	}
}

func (s *segFile) discard() {
	_ = s.f.Close()
	_ = s.fs.Remove(s.name)
}

// fileSink writes a file from its start to its end.
type fileSink struct {
	f        file
	off      int64
	unsynced int
	closing  *atomic.Bool
}

func (w *fileSink) write(b []byte) error {
	if w.closing.Load() {
		return ErrClosed
	}
	if _, err := w.f.WriteAt(b, w.off); err != nil {
		return err
	}
	w.off += int64(len(b))
	if w.unsynced += len(b); w.unsynced < syncEvery {
		return nil
	}
	w.unsynced = 0

	return w.f.Sync()
}

// runRef is a run on disk and what of it counts.
type runRef struct {
	*run
	id   uint64
	file *segFile

	// from is the height of the first block, and use the number of blocks
	// that count. A reorganization lowers it.
	from, use int32
}

func (r *runRef) to() int32 { return r.from + r.use }

func (r *runRef) fileSize() int64 {
	if r.run == nil {
		return 0
	}

	return r.size
}

func (r *runRef) limit() uint32 { return r.groupsOf(r.use) }

// base is what is on disk at some moment. It doesn't change.
type base struct {
	runs []runRef
	refs atomic.Int64
}

func newBase(runs []runRef) *base {
	b := &base{runs: runs}
	b.refs.Store(1)
	for _, r := range runs {
		r.file.refs.Add(1)
	}

	return b
}

func (b *base) release() {
	if b.refs.Add(-1) > 0 {
		return
	}
	for _, r := range b.runs {
		r.file.release()
	}
}

// end returns the height after the first runs without a gap.
func (b *base) end() int32 {
	end := int32(0)
	for _, r := range b.runs {
		if r.from != end {
			break
		}
		end = r.to()
	}

	return end
}

func (b *base) infos() []RunInfo {
	infos := make([]RunInfo, len(b.runs))
	for i, r := range b.runs {
		infos[i] = RunInfo{
			r.id, r.from, r.to(), uint64(r.txs) + r.postings,
		}
	}

	return infos
}

// Prepared is a block in the form that the store keeps in memory, which is a run.
type Prepared struct {
	Height int32
	Hash   chainhash.Hash
	run    *run
}

// Entries returns the number of transactions and of addresses that they involve.
func (p *Prepared) Entries() int { return int(p.run.txs) + int(p.run.postings) }

// Size returns about how many bytes of memory the block takes.
func (p *Prepared) Size() int { return int(p.run.memory()) }

// writeBlocks makes one run on disk from consecutive blocks.
func (s *Store) writeBlocks(blocks []*Prepared, workers int) (runRef, error) {
	parts := make([]part, len(blocks))
	for i, b := range blocks {
		if b.Height != blocks[0].Height+int32(i) {
			return runRef{}, fmt.Errorf("%w: block %d comes %d "+
				"blocks after %d", ErrOrder, b.Height, i,
				blocks[0].Height)
		}
		parts[i] = part{b.run, 1}
	}
	ref, err := s.writeFileRun(blocks[0].Height, int32(len(blocks)),
		func(to sink) (int64, int64, error) {
			return mergeRuns(to, parts, workers)
		})
	s.buried.Add(ref.fileSize())

	return ref, err
}

// Options configures a Store.
type Options struct {
	Policy Policy

	// Addrs is whether the store must have addresses too. If it has them
	// already, it goes on to add them in any case.
	Addrs bool

	// Workers is the number of goroutines that work on one merge.
	Workers int

	// Bulk is set to build the index with AddBlocks, in any order. Otherwise,
	// Open drops what is behind a gap.
	Bulk bool
}

// DefaultOptions returns the options that a node should use.
func DefaultOptions() Options {
	return Options{
		Policy: DefaultPolicy(), Workers: max(1, runtime.GOMAXPROCS(0)/2),
	}
}

// Store is an index of a chain of blocks, from the genesis block on.
type Store struct {
	fs   fileSystem
	salt Salt
	opts Options

	// mu guards the fields below. It is never held during I/O.
	mu      sync.RWMutex
	changed *sync.Cond
	core    *Core
	window  []*Prepared
	base    *base
	fail    error
	closed  bool

	// commitMu is held while a new base is made durable.
	commitMu sync.Mutex

	nextID  atomic.Uint64
	closing atomic.Bool
	wg      sync.WaitGroup

	buried, merged, merges atomic.Int64
}

// ErrOptions is returned for a store without addresses if some are wanted or given.
var ErrOptions = errors.New("index has no addresses")

// Open opens the store in a directory, and makes one if there is none. The caller
// must then compare its blocks with those of the chain, call Truncate if they
// differ, and connect those that are missing.
func Open(dir string, opts Options) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	return open(osDir(dir), opts)
}

// Remove deletes the store in a directory, which no one may have open.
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

func open(fs fileSystem, opts Options) (*Store, error) {
	raw, err := readFile(fs, manifestName)
	var m *manifest
	switch {
	case errors.Is(err, os.ErrNotExist):
		m = &manifest{addrs: opts.Addrs}
		if _, err := rand.Read(m.salt[:]); err != nil {
			return nil, err
		}
		if err := m.commit(fs); err != nil {
			return nil, err
		}

	case err != nil:
		return nil, err

	default:
		if m, err = decodeManifest(raw); err != nil {
			return nil, err
		}
	}
	if opts.Addrs && !m.addrs {
		return nil, ErrOptions
	}
	opts.Addrs = m.addrs
	if err := removeUnnamed(fs, m); err != nil {
		return nil, err
	}

	s := &Store{fs: fs, salt: m.salt, opts: opts, core: NewCore(opts.Policy)}
	s.changed = sync.NewCond(&s.mu)
	s.nextID.Store(m.nextID)
	runs := make([]runRef, len(m.runs))
	for i, e := range m.runs {
		runs[i], err = s.openRun(e)
		if err != nil {
			for _, r := range runs[:i] {
				_ = r.file.f.Close()
			}

			return nil, err
		}
	}
	s.base = newBase(runs)
	if end := s.base.end(); !opts.Bulk {
		if err := s.cut(end); err != nil {
			s.base.release()
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.step(Changed{s.base.infos()})

	return s, nil
}

func (s *Store) openRun(e runEntry) (runRef, error) {
	name := runName(e.id)
	f, err := s.fs.Open(name)
	if err != nil {
		return runRef{}, err
	}
	file := &segFile{fs: s.fs, f: f, name: name}
	r, err := openRun(file, e.size, e.indexOff, e.blocks)
	if err != nil {
		_ = f.Close()
		return runRef{}, fmt.Errorf("%s: %w", name, err)
	}

	return runRef{run: r, id: e.id, file: file, from: e.from, use: e.use}, nil
}

// removeUnnamed deletes files that a crash has left behind.
func removeUnnamed(fs fileSystem, m *manifest) error {
	keep := make(map[string]bool)
	for _, r := range m.runs {
		keep[runName(r.id)] = true
	}
	names, err := fs.List()
	if err != nil {
		return err
	}
	for _, name := range names {
		ours := strings.HasSuffix(name, runSuffix) ||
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

// writeFileRun writes a run to a new file and makes it durable, but for its name.
func (s *Store) writeFileRun(from, blocks int32,
	write func(sink) (int64, int64, error)) (runRef, error) {

	id := s.nextID.Add(1)
	name := runName(id)
	f, err := s.fs.Create(name)
	if err != nil {
		return runRef{}, err
	}
	file := &segFile{fs: s.fs, f: f, name: name}
	size, indexOff, err := write(&fileSink{f: f, closing: &s.closing})
	if err == nil {
		err = f.Sync()
	}
	var r *run
	if err == nil {
		r, err = openRun(file, size, indexOff, blocks)
	}
	if err != nil {
		file.discard()
		return runRef{}, err
	}

	return runRef{run: r, id: id, file: file, from: from, use: blocks}, nil
}

// commit makes some runs the durable ones and lets readers see them. The caller
// holds commitMu. Then is called in the end, with mu held.
//
// After an error nobody knows which of the two manifests a restart will find. So
// the store can't go on, and the files of both must stay.
func (s *Store) commit(runs []runRef, then func()) error {
	m := &manifest{
		salt: s.salt, addrs: s.opts.Addrs, nextID: s.nextID.Load() + 1,
	}
	keep := make(map[uint64]bool, len(runs))
	for _, r := range runs {
		keep[r.id] = true
		m.runs = append(m.runs, runEntry{
			id: r.id, from: r.from, blocks: int32(len(r.blocks)),
			use: r.use, size: r.size, indexOff: r.indexOff,
		})
	}
	err := m.commit(s.fs)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.failed(err)
		for _, r := range runs {
			if r.file.refs.Load() == 0 {
				_ = r.file.f.Close()
			}
		}

		return err
	}
	old := s.base
	s.base = newBase(runs)
	for _, r := range old.runs {
		if !keep[r.id] {
			r.file.obsolete.Store(true)
		}
	}
	old.release()
	s.step(Changed{s.base.infos()})
	if then != nil {
		then()
	}

	return nil
}

// failed stops the store. The caller holds mu.
func (s *Store) failed(err error) {
	s.fail = cmp.Or(s.fail, err)
	s.changed.Broadcast()
}

// usable returns why the store can't go on, if it can't. The caller holds mu.
func (s *Store) usable() error {
	if s.closed {
		return ErrClosed
	}

	return s.fail
}

// step gives an event to the core and starts what it asks for. The caller holds
// mu.
func (s *Store) step(event Event) {
	effects := s.core.Step(event)
	s.changed.Broadcast()
	if s.usable() != nil {
		return
	}
	for _, effect := range effects {
		s.wg.Go(func() {
			var err error
			switch e := effect.(type) {
			case BuryEffect:
				err = s.bury(e)
			case MergeEffect:
				err = s.merge(e)
			}
			if err != nil {
				s.mu.Lock()
				s.failed(err)
				s.mu.Unlock()
			}
		})
	}
}

// bury writes the oldest blocks of the window.
func (s *Store) bury(e BuryEffect) error {
	s.mu.RLock()
	blocks := s.window[:e.Blocks]
	s.mu.RUnlock()

	ref, err := s.writeBlocks(blocks, s.opts.Workers)
	if err != nil {
		return err
	}

	s.commitMu.Lock()
	defer s.commitMu.Unlock()

	return s.commit(append(slices.Clone(s.base.runs), ref), func() {
		s.window = slices.Clone(s.window[e.Blocks:])
		s.step(Buried(e))
	})
}

// merge replaces some neighbors by one run. Readers go on with the old ones, and
// blocks are connected, written and removed meanwhile.
func (s *Store) merge(e MergeEffect) error {
	s.mu.RLock()
	var in []runRef
	for _, r := range s.base.runs {
		if slices.Contains(e.Runs, r.id) {
			r.file.refs.Add(1)
			in = append(in, r)
		}
	}
	s.mu.RUnlock()
	defer func() {
		for _, r := range in {
			r.file.release()
		}
	}()
	over := func() { s.step(Merged(e)) }
	if len(in) == 0 {
		s.mu.Lock()
		defer s.mu.Unlock()
		over()

		return nil
	}

	// A cut may have left a gap after an input, if new runs didn't close it.
	// There is none between them otherwise.
	parts := make([]part, len(in))
	blocks := int32(0)
	for i, r := range in {
		if r.from != in[0].from+blocks {
			return errors.New("merge of runs that don't follow " +
				"each other")
		}
		parts[i] = part{r.run, r.use}
		blocks += r.use
	}
	out, err := s.writeFileRun(in[0].from, blocks,
		func(to sink) (int64, int64, error) {
			return mergeRuns(to, parts, s.opts.Workers)
		})
	if err != nil {
		return err
	}
	s.merged.Add(out.size)

	s.commitMu.Lock()
	defer s.commitMu.Unlock()

	// A reorganization may have removed blocks since. What it left of the
	// inputs is their beginning, so the new run is cut at the same height.
	var (
		runs []runRef
		end  int32
		at   = -1
	)
	for _, r := range s.base.runs {
		if !slices.Contains(e.Runs, r.id) {
			runs = append(runs, r)
			continue
		}
		if at < 0 {
			at = len(runs)
			runs = append(runs, out)
		}
		end = r.to()
	}
	if at < 0 {
		out.file.discard()
		s.mu.Lock()
		defer s.mu.Unlock()
		over()

		return nil
	}
	runs[at].use = end - out.from
	s.merges.Add(1)

	return s.commit(runs, over)
}

// cut drops all blocks on disk from a height on. The caller holds commitMu, or is
// alone.
func (s *Store) cut(height int32) error {
	var runs []runRef
	same := true
	for _, r := range s.base.runs {
		if r.to() > height {
			r.use = height - r.from
			same = false
		}
		if r.use > 0 {
			runs = append(runs, r)
		}
	}
	if same {
		return nil
	}

	return s.commit(runs, nil)
}

// tip returns the height after the newest block. The caller holds mu.
func (s *Store) end() int32 {
	if n := len(s.window); n > 0 {
		return s.window[n-1].Height + 1
	}

	return s.base.end()
}

// End returns the number of blocks in the index, which is one more than the height
// of the newest one.
func (s *Store) End() int32 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.end()
}

// Salt returns the secret that the hashes of addresses depend on.
func (s *Store) Salt() *Salt { return &s.salt }

// Addrs returns whether the store has addresses.
func (s *Store) Addrs() bool { return s.opts.Addrs }

// Prepare does the part of adding a block that can be done in any order, and at the
// same time as that of others.
func (s *Store) Prepare(b *Block) (*Prepared, error) {
	if !s.opts.Addrs && len(b.Addrs) > 0 {
		return nil, ErrOptions
	}
	to := &memSink{}
	size, indexOff, err := buildRun(to, &s.salt, b)
	if err != nil {
		return nil, err
	}
	r, err := openRun(memSource(slices.Clip(to.b)), size, indexOff, 1)

	return &Prepared{b.Height, b.Hash, r}, err
}

// Connect adds a block at the end. It does no I/O, but waits if the disk can't keep
// up.
func (s *Store) Connect(b *Prepared) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.usable() == nil && s.core.Full() {
		s.changed.Wait()
	}
	if err := s.usable(); err != nil {
		return err
	}
	if b.Height != s.end() {
		return fmt.Errorf("%w: block %d after %d blocks", ErrOrder,
			b.Height, s.end())
	}
	s.window = append(slices.Clip(s.window), b)
	s.step(Connected{b.Entries()})

	return nil
}

// Extend adds the blocks up to a height, which it gets from the given function. That
// is called from several goroutines, in about the order of the chain.
func (s *Store) Extend(end int32, workers int,
	load func(height int32) (*Block, error)) error {

	from := s.End()
	if from >= end {
		return nil
	}

	return ordered(int(end-from), workers, func(i int) (*Prepared, error) {
		b, err := load(from + int32(i))
		if err != nil {
			return nil, err
		}

		return s.Prepare(b)
	}, s.Connect)
}

// SetPolicy changes the policy from now on.
func (s *Store) SetPolicy(p Policy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.core.policy = p
	s.step(Changed{s.base.infos()})
}

// Truncate drops all blocks from a height on.
func (s *Store) Truncate(height int32) error {
	// Blocks that are on their way to the disk can't be stopped.
	for {
		s.mu.Lock()
		for s.usable() == nil && s.core.burying > 0 &&
			height < s.window[0].Height+int32(s.core.burying) {

			s.changed.Wait()
		}
		if err := s.usable(); err != nil {
			s.mu.Unlock()
			return err
		}
		if n := min(s.end()-height, int32(len(s.window))); n > 0 {
			s.window = slices.Clone(s.window[:len(s.window)-int(n)])
			s.step(Disconnected{int(n)})
		}
		done := s.end() <= height || len(s.window) > 0
		s.mu.Unlock()
		if done {
			return nil
		}

		s.commitMu.Lock()
		err := s.cut(height)
		s.commitMu.Unlock()
		if err != nil {
			return err
		}
	}
}

// AddBlocks writes consecutive blocks to disk that may be anywhere in the chain.
// They must not be there yet. It is safe for concurrent use.
func (s *Store) AddBlocks(blocks []*Prepared) error {
	ref, err := s.writeBlocks(blocks, 1)
	if err != nil {
		return err
	}

	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	s.mu.RLock()
	err = s.usable()
	s.mu.RUnlock()
	runs := slices.Clone(s.base.runs)
	at := 0
	for at < len(runs) && runs[at].from < ref.from {
		at++
	}
	if at > 0 && runs[at-1].to() > ref.from ||
		at < len(runs) && ref.to() > runs[at].from {

		err = cmp.Or(err, fmt.Errorf("%w: %d blocks from %d are there "+
			"already", ErrOrder, len(blocks), ref.from))
	}
	if err != nil {
		ref.file.discard()
		return err
	}

	return s.commit(slices.Insert(runs, at, ref), nil)
}

// Flush writes all blocks to disk, and returns once nothing is under way.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.step(Drain{})
	for s.usable() == nil && (len(s.window) > 0 || !s.core.Idle()) {
		s.changed.Wait()
	}

	return s.usable()
}

// Close ends the store. Blocks that are only in memory are lost if Flush wasn't
// called.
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
	if errors.Is(s.fail, ErrClosed) {
		return nil
	}

	return s.fail
}

// Stats describes a store.
type Stats struct {
	Blocks, Window int32
	Runs           int

	Txs, Addrs, Postings uint64

	// TxBytes and AddrBytes are what both kinds of entries take on disk, and
	// DiskBytes is the size of all files.
	TxBytes, AddrBytes, DiskBytes int64

	// MemoryBytes is about what the store takes in memory.
	MemoryBytes int64

	// These count what was written since the store was opened.
	BuryBytes, MergeBytes, Merges int64
}

// Stats returns numbers about the store.
func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Stats{
		Blocks: s.end(), Window: int32(len(s.window)),
		Runs: len(s.base.runs), BuryBytes: s.buried.Load(),
		MergeBytes: s.merged.Load(), Merges: s.merges.Load(),
	}
	for _, r := range s.base.runs {
		st.Txs += uint64(r.txs)
		st.Addrs += r.keys
		st.Postings += r.postings
		st.TxBytes += r.txLen
		st.AddrBytes += r.addrLen
		st.DiskBytes += r.size
		st.MemoryBytes += r.memory()
	}
	for _, b := range s.window {
		st.MemoryBytes += b.run.memory()
	}

	return st
}

// EachHash calls f with every block on disk by height until it returns false.
func (s *Store) EachHash(f func(int32, chainhash.Hash) bool) error {
	snap, err := s.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Release()
	for i := range snap.base.runs {
		r := &snap.base.runs[i]
		height, more := r.from, true
		err := r.readPaged(r.hashOff, hashEntry, 0, int(r.use),
			func(b []byte) error {
				for ; more && len(b) > 0; b = b[hashEntry:] {
					more = f(height, chainhash.Hash(
						b[:hashEntry]))
					height++
				}

				return nil
			})
		if !more || err != nil {
			return err
		}
	}

	return nil
}

// BlockHash returns the hash of the block at a height, and whether it is there.
func (s *Store) BlockHash(height int32) (chainhash.Hash, bool, error) {
	snap, err := s.Snapshot()
	if err != nil {
		return chainhash.Hash{}, false, err
	}
	defer snap.Release()
	for _, b := range snap.window {
		if b.Height == height {
			return b.Hash, true, nil
		}
	}
	for i := range snap.base.runs {
		r := &snap.base.runs[i]
		if r.from <= height && height < r.to() {
			h, err := r.blockHash(height - r.from)
			return h, err == nil, err
		}
	}

	return chainhash.Hash{}, false, nil
}
