// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync/atomic"
)

const (
	// fileMagic ends every delta file. Its last byte is the version.
	fileMagic = "btcdcd\x00\x02"

	// sectionSize is the size of a section in the footer: offset, length and
	// number of entries.
	sectionSize = 8 + 8 + 4

	// footerSize is the size of the footer: the two heights, the creates and
	// the spends of each shard, the checksum of all that, and the magic.
	footerSize = 4 + 4 + 2*NumShards*sectionSize + 4 + len(fileMagic)
)

// ErrCorrupt is returned when a delta file doesn't hold what was written.
var ErrCorrupt = errors.New("corrupt delta file")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// deltaFile is a delta on disk. A file is written once and never changed. The
// sections come first, and may have gaps between them. The footer that locates them
// comes last, so a file that wasn't finished has no valid footer.
type deltaFile struct {
	f      *os.File
	path   string
	shards [NumShards]struct{ creates, spends fileSection }
}

// Store merges deltas that may be larger than memory. For files, a task of a merge
// only has one block of each list in memory, so it needs less than a megabyte however
// large the deltas are.
type Store struct {
	// Dir is the directory of the files.
	Dir string

	// Salt is the salt that all deltas of the store are built with.
	Salt Salt

	// SpillAt is the number of entries from which on a merge writes its
	// result to a file.
	SpillAt int

	// First is the height of the first block of the chain that the deltas
	// are of. It is zero for a whole chain. Above zero, the chain goes on
	// from a set of coins that the deltas don't have, and Resolve leaves
	// the spends that it can't match to the caller.
	First int32

	written atomic.Int64
}

// Written returns how many bytes of files the store has written.
func (s *Store) Written() int64 { return s.written.Load() }

// Merge is like the function Merge, but writes a large result to disk. It leaves
// both operands alone; the caller removes them once the result is safe. The
// matches are not reported if match is nil.
func (s *Store) Merge(left, right *Delta, match Matcher,
	par Parallel) (*Delta, error) {

	total := left.numCreates + left.numSpends + right.numCreates +
		right.numSpends
	if total < s.SpillAt {
		return Merge(left, right, match, par)
	}
	if err := adjacent(left, right); err != nil {
		return nil, err
	}

	return s.write([]*Delta{left, right}, func(w *fileWriter) error {
		return par(NumShards, func(i int) error {
			tmp := scratches.Get().(*scratch)
			defer tmp.free()

			w.open(i, tmp)
			err := mergeShard(left, right, i, tmp, match)
			if err != nil {
				return err
			}

			return w.close(i, tmp)
		})
	})
}

// Write writes a delta in memory to a file, and returns the delta that reads
// it back.
func (s *Store) Write(d *Delta) (*Delta, error) {
	return s.write([]*Delta{d}, func(w *fileWriter) error {
		return Serial(NumShards, func(i int) error {
			tmp := scratches.Get().(*scratch)
			defer tmp.free()

			w.open(i, tmp)
			c, sp := &tmp.leftCreates, &tmp.leftSpends
			for d.openCreates(c, i, nil); c.ok; c.next() {
				if err := tmp.creates.add(c.entry()); err != nil {
					return err
				}
			}
			for d.openSpends(sp, i); sp.ok; sp.next() {
				if err := tmp.spends.add(sp.entry()); err != nil {
					return err
				}
			}
			if err := cmp.Or(c.err, sp.err); err != nil {
				return err
			}

			return w.close(i, tmp)
		})
	})
}

// write returns the delta of the file that fill writes. It covers the ranges of the
// operands, and no section of it takes more bytes than those of the operands together.
func (s *Store) write(operands []*Delta,
	fill func(*fileWriter) error) (*Delta, error) {

	out := &Delta{
		from: operands[0].from, to: operands[len(operands)-1].to,
		salt: s.Salt,
	}
	w, err := s.create(out.Range())
	if err != nil {
		return nil, err
	}
	for i := range w.d.shards {
		var creates, spends int64
		for _, d := range operands {
			c, sp := d.size(i)
			creates += c
			spends += sp
		}
		shard := &w.d.shards[i]
		shard.creates.offset = w.end
		w.end += fileRoom(creates)
		shard.spends.offset = w.end
		w.end += fileRoom(spends)
	}
	err = fill(w)
	if err == nil {
		err = w.finish(out)
	}
	if err != nil {
		w.abort()
		return nil, err
	}

	return out, nil
}

// Open opens the file of the delta of a range.
func (s *Store) Open(r Range) (*Delta, error) {
	path := s.path(r)
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	d, err := openDelta(f, path)
	if err == nil && d.Range() != r {
		err = fmt.Errorf("%w: %s holds %v", ErrCorrupt, path, d.Range())
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	d.salt = s.Salt

	return d, nil
}

// Remove deletes the file of a delta, if it has one. The delta can't be used
// any more.
func (s *Store) Remove(d *Delta) error {
	if d.file == nil {
		return nil
	}

	return errors.Join(d.file.f.Close(), os.Remove(d.file.path))
}

// OnDisk returns whether the delta is in a file.
func (d *Delta) OnDisk() bool { return d.file != nil }

// Path returns the path of the delta's file, or an empty string if it has none.
func (d *Delta) Path() string {
	if d.file == nil {
		return ""
	}

	return d.file.path
}

// Close closes the file of a delta, if it has one.
func (d *Delta) Close() error {
	if d.file == nil {
		return nil
	}

	return d.file.f.Close()
}

func (s *Store) path(r Range) string {
	return filepath.Join(s.Dir, fmt.Sprintf("%08d-%08d.delta", r.From, r.To))
}

// fileWriter writes the shards of a delta. They all have their place from the start,
// so they can be written at the same time.
type fileWriter struct {
	d *deltaFile

	// end is where the last section ends at most.
	end int64

	// final is the name the file gets once it is complete and synced.
	final string

	// written counts the bytes of the store's finished files.
	written *atomic.Int64
}

func (s *Store) create(r Range) (*fileWriter, error) {
	final := s.path(r)
	f, err := os.Create(final + ".tmp")
	if err != nil {
		return nil, err
	}

	return &fileWriter{
		d: &deltaFile{f: f, path: f.Name()}, final: final,
		written: &s.written,
	}, nil
}

// open starts to write one shard with the writers of tmp.
func (w *fileWriter) open(shard int, tmp *scratch) {
	s := &w.d.shards[shard]
	tmp.creates.openFile(w.d.f, s.creates.offset)
	tmp.spends.openFile(w.d.f, s.spends.offset)
}

// close ends what open has started.
func (w *fileWriter) close(shard int, tmp *scratch) error {
	s := &w.d.shards[shard]
	var err error
	if s.creates, err = tmp.creates.inFile(); err != nil {
		return err
	}
	s.spends, err = tmp.spends.inFile()

	return err
}

// finish makes the file durable and fills in the delta that reads it.
func (w *fileWriter) finish(out *Delta) error {
	le := binary.LittleEndian
	footer := make([]byte, 0, footerSize)
	footer = le.AppendUint32(footer, uint32(out.from))
	footer = le.AppendUint32(footer, uint32(out.to))
	size := int64(footerSize)
	for i := range w.d.shards {
		s := &w.d.shards[i]
		for _, sec := range []*fileSection{&s.creates, &s.spends} {
			footer = le.AppendUint64(footer, uint64(sec.offset))
			footer = le.AppendUint64(footer, uint64(sec.length))
			footer = le.AppendUint32(footer, sec.count)
			size += sec.length
		}
	}
	footer = le.AppendUint32(footer, crc32.Checksum(footer, castagnoli))
	footer = append(footer, fileMagic...)

	if _, err := w.d.f.WriteAt(footer, w.end); err != nil {
		return err
	}
	if err := w.d.f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(w.d.path, w.final); err != nil {
		return err
	}
	w.d.path = w.final
	w.written.Add(size)
	out.setFile(w.d)

	return syncDir(filepath.Dir(w.final))
}

func (w *fileWriter) abort() {
	_ = w.d.f.Close()
	_ = os.Remove(w.d.path)
}

// syncDir makes a rename in the directory durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()

	return d.Sync()
}

// openDelta reads and checks the footer of a file.
func openDelta(f *os.File, path string) (*Delta, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	body := info.Size() - int64(footerSize)
	if body < 0 {
		return nil, fmt.Errorf("%w: %s is too short", ErrCorrupt, path)
	}
	footer := make([]byte, footerSize)
	if _, err := f.ReadAt(footer, body); err != nil {
		return nil, err
	}

	le := binary.LittleEndian
	sum := footerSize - len(fileMagic) - 4
	if string(footer[sum+4:]) != fileMagic ||
		le.Uint32(footer[sum:]) !=
			crc32.Checksum(footer[:sum], castagnoli) {

		return nil, fmt.Errorf("%w: %s has a bad footer", ErrCorrupt,
			path)
	}

	d := &Delta{
		from: int32(le.Uint32(footer)),
		to:   int32(le.Uint32(footer[4:])),
	}
	file := &deltaFile{f: f, path: path}
	b := footer[8:]
	for i := range file.shards {
		s := &file.shards[i]
		for _, sec := range []*fileSection{&s.creates, &s.spends} {
			sec.offset = int64(le.Uint64(b))
			sec.length = int64(le.Uint64(b[8:]))
			sec.count = le.Uint32(b[16:])
			b = b[sectionSize:]
			if sec.offset < 0 || sec.length < 0 || sec.offset > body ||
				sec.length > body-sec.offset {

				return nil, fmt.Errorf("%w: %s has a bad section",
					ErrCorrupt, path)
			}
		}
	}
	d.setFile(file)

	return d, nil
}

// setFile makes d the delta that reads a file.
func (d *Delta) setFile(file *deltaFile) {
	d.file, d.numCreates, d.numSpends = file, 0, 0
	for i := range file.shards {
		d.numCreates += int(file.shards[i].creates.count)
		d.numSpends += int(file.shards[i].spends.count)
	}
}

// Resolve reports the match of every spend of d to match. The deltas of prefix
// must cover every block below d, in any number of ranges. They and d are only
// read, so that d can still be merged later, without reporting its matches
// again.
//
// It is an error if a coin was never created, or was spent within the prefix by
// a block of the same delta. A coin that is spent by different deltas is
// reported to each of them. The merges find that later, like any double spend,
// so the matches are only sound once the whole chain has been merged.
func (s *Store) Resolve(prefix []*Delta, d *Delta, match Matcher,
	par Parallel) error {

	next := s.First
	for _, p := range append(prefix[:len(prefix):len(prefix)], d) {
		if p.from != next {
			return fmt.Errorf("%w: no delta starts at %d",
				ErrNotAdjacent, next)
		}
		next = p.to
	}

	return par(NumShards, func(i int) error {
		tmp := scratches.Get().(*scratch)
		defer tmp.free()

		return resolveShard(prefix, d, i, tmp, match, s.First > 0)
	})
}
