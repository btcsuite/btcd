// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// partBits is the number of leading hash bits that pick a part. Finish
	// sorts one part at a time per goroutine.
	partBits = 8
	numParts = 1 << partBits

	// spillAt is the size at which a part in memory is moved to its file.
	spillAt = 256 << 10

	partSuffix = ".part"
)

// Loader creates a store from coins in any order, such as those of another
// database. It writes every coin twice, and needs memory for a few of 256 parts.
type Loader struct {
	fs    fileSystem
	salt  coindelta.Salt
	parts [numParts]part
}

type part struct {
	buf   []byte
	f     file
	coins uint32
	size  int64
}

// NewLoader starts a store in a directory, which is created if needed.
func NewLoader(dir string) (*Loader, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	return newLoader(osDir(dir))
}

func newLoader(fs fileSystem) (*Loader, error) {
	_, err := fs.Size(manifestName)
	if err == nil {
		return nil, ErrExists
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// An earlier attempt may have left files behind.
	if err := removeUnnamed(fs, &manifest{}); err != nil {
		return nil, err
	}
	salt, err := newSalt()

	return &Loader{fs: fs, salt: salt}, err
}

func partName(i int) string { return fmt.Sprintf("%03d%s", i, partSuffix) }

// Add adds a coin. No outpoint may be added twice.
func (l *Loader) Add(op *wire.OutPoint, value []byte) error {
	i := int(l.salt.Hash(op) >> (64 - partBits))
	p := &l.parts[i]
	p.buf = appendCoin(p.buf, op, value)
	p.coins++
	if len(p.buf) < spillAt {
		return nil
	}
	if p.f == nil {
		f, err := l.fs.Create(partName(i))
		if err != nil {
			return err
		}
		p.f = f
	}
	if _, err := p.f.WriteAt(p.buf, p.size); err != nil {
		return err
	}
	p.size += int64(len(p.buf))
	p.buf = p.buf[:0]

	return nil
}

// Abort deletes what was written.
func (l *Loader) Abort() {
	for i := range l.parts {
		l.drop(i)
	}
}

func (l *Loader) drop(i int) {
	p := &l.parts[i]
	if p.f != nil {
		_ = p.f.Close()
		_ = l.fs.Remove(partName(i))
	}
	*p = part{}
}

// Finish writes the store, whose coins are those after the given block. The
// store exists once Finish has returned without an error.
func (l *Loader) Finish(height int32, hash chainhash.Hash) error {
	defer l.Abort()
	var (
		runs [numShards]*run
		errs [numShards]error
		next atomic.Int64
		wg   sync.WaitGroup
	)
	for range min(numShards, runtime.GOMAXPROCS(0)) {
		wg.Go(func() {
			for {
				shard := int(next.Add(1)) - 1
				if shard >= numShards {
					return
				}
				runs[shard], errs[shard] = l.shard(shard)
			}
		})
	}
	wg.Wait()
	defer closeRuns(runs[:])
	if err := errors.Join(errs[:]...); err != nil {
		return err
	}

	return commitRuns(l.fs, l.salt, height, hash, runs[:])
}

func closeRuns(runs []*run) {
	for _, r := range runs {
		if r != nil {
			_ = r.file.f.Close()
		}
	}
}

// commitRuns writes the manifest of a new store that has one run a shard.
func commitRuns(fs fileSystem, salt coindelta.Salt, height int32,
	hash chainhash.Hash, runs []*run) error {

	m := &manifest{
		salt: salt, height: height, hash: hash, nextID: 2*numShards + 1,
	}
	for _, r := range runs {
		if r == nil {
			continue
		}
		m.runs = append(m.runs, runEntry{
			id: r.id, shard: r.shard, file: r.file.id, off: r.off,
			n: r.n, pages: uint32(len(r.first)),
		})
	}

	return m.commit(fs)
}

// NumShards is the number of parts that Build asks for.
const NumShards = numShards

// Build creates a store from coins that are sorted already. For every shard, the
// function coins passes the ones whose salted hash starts with the bits of the
// shard's number to add, in the order of the hash and then the outpoint. It is
// called by the given number of goroutines. The coins are those after the given
// block. Coins are written once, and need memory for eight bytes each while their
// shard is being written.
//
// The store exists once Build has returned without an error.
func Build(dir string, salt coindelta.Salt, height int32, hash chainhash.Hash,
	workers int, coins func(shard int, add func(op *wire.OutPoint,
		value []byte) error) error) error {

	// This checks the directory and cleans it up.
	l, err := NewLoader(dir)
	if err != nil {
		return err
	}

	return build(l.fs, salt, height, hash, workers, coins)
}

func build(fs fileSystem, salt coindelta.Salt, height int32,
	hash chainhash.Hash, workers int, coins func(int,
		func(*wire.OutPoint, []byte) error) error) error {

	var (
		runs [numShards]*run
		errs [numShards]error
		next atomic.Int64
		stop atomic.Bool
		wg   sync.WaitGroup
	)
	for range min(numShards, max(workers, 1)) {
		wg.Go(func() {
			for !stop.Load() {
				shard := int(next.Add(1)) - 1
				if shard >= numShards {
					return
				}
				runs[shard], errs[shard] = buildShard(
					fs, salt, shard, coins,
				)
				if errs[shard] != nil {
					stop.Store(true)
				}
			}
		})
	}
	wg.Wait()
	defer closeRuns(runs[:])
	if err := errors.Join(errs[:]...); err != nil {
		for _, r := range runs {
			if r != nil {
				_ = fs.Remove(r.file.name)
			}
		}

		return err
	}

	return commitRuns(fs, salt, height, hash, runs[:])
}

func buildShard(fs fileSystem, salt coindelta.Salt, shard int,
	coins func(int, func(*wire.OutPoint, []byte) error) error) (*run,
	error) {

	id := uint64(shard + 1)
	w, err := newSegWriter(fs, id)
	if err != nil {
		return nil, err
	}
	var (
		rw       = w.beginUnsized(numShards+id, shard)
		last     wire.OutPoint
		lastHash uint64
	)
	err = coins(shard, func(op *wire.OutPoint, value []byte) error {
		hash := salt.Hash(op)
		switch {
		case shardOf(hash) != shard:
			return fmt.Errorf("coin %v is not in shard %d", op, shard)

		case rw.added > 0 && (hash < lastHash || hash == lastHash &&
			compareOutpoints(op, &last) <= 0):

			return errOrder

		case rw.added == maxRunCoins:
			return errors.New("too many coins in a shard")
		}
		last, lastHash = *op, hash

		return rw.add(hash, op, value)
	})
	if err != nil || rw.added == 0 {
		w.abort()
		return nil, err
	}
	r, err := rw.finish()
	if err == nil {
		err = w.finish()
	}
	if err != nil {
		w.abort()
		return nil, err
	}

	return r, nil
}

func (l *Loader) shard(shard int) (*run, error) {
	const each = numParts / numShards
	n := uint64(0)
	for i := shard * each; i < (shard+1)*each; i++ {
		n += uint64(l.parts[i].coins)
	}
	if n == 0 {
		return nil, nil
	}
	if n > maxRunCoins {
		return nil, errors.New("too many coins in a shard")
	}
	id := uint64(shard + 1)
	w, err := newSegWriter(l.fs, id)
	if err != nil {
		return nil, err
	}
	rw := w.begin(numShards+id, shard, uint32(n))
	for i := shard * each; i < (shard+1)*each; i++ {
		if err := l.sortPart(i, rw); err != nil {
			w.abort()
			return nil, err
		}
		l.drop(i)
	}
	r, err := rw.finish()
	if err == nil {
		err = w.finish()
	}
	if err != nil {
		w.abort()
		return nil, err
	}

	return r, nil
}

func (l *Loader) sortPart(i int, to *runWriter) error {
	p := &l.parts[i]
	if p.coins == 0 {
		return nil
	}
	data := p.buf
	if p.f != nil {
		data = make([]byte, p.size, p.size+int64(len(p.buf)))
		if _, err := p.f.ReadAt(data, 0); err != nil && err != io.EOF {
			return err
		}
		data = append(data, p.buf...)
	}

	type entry struct {
		hash uint64
		rest []byte
	}
	var op wire.OutPoint
	entries := make([]entry, 0, p.coins)
	for rest := data; len(rest) > 0; {
		at := rest
		var err error
		if _, rest, err = nextCoin(rest, &op); err != nil {
			return err
		}
		entries = append(entries, entry{l.salt.Hash(&op), at})
	}
	decode := func(e *entry) (wire.OutPoint, []byte) {
		var op wire.OutPoint

		// The coin was decoded once already.
		value, _, _ := nextCoin(e.rest, &op)

		return op, value
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if a.hash != b.hash {
			return cmp.Compare(a.hash, b.hash)
		}
		x, _ := decode(&a)
		y, _ := decode(&b)

		return compareOutpoints(&x, &y)
	})
	var prev wire.OutPoint
	for j := range entries {
		op, value := decode(&entries[j])
		if j > 0 && op == prev {
			return fmt.Errorf("coin %v was added twice", op)
		}
		prev = op
		if err := to.add(entries[j].hash, &op, value); err != nil {
			return err
		}
	}

	return nil
}
