// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sort"
	"sync/atomic"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// pageSize is what a lookup reads. A coin never crosses a page, unless
	// it is too large for one and gets several of its own.
	pageSize = 4096

	// pageHeader is the size of a page's checksum, number of coins, and
	// number of bytes used.
	pageHeader = 4 + 2 + 2

	// maxValue is more than any coin needs: scripts of more than 10,000
	// bytes can't be spent.
	maxValue = 1 << 15

	// syncEvery is how much a merge writes before it waits for the disk, so
	// that the system never has a large backlog that a lookup would have to
	// wait behind.
	syncEvery = 16 << 20

	// readAhead is what a merge reads at a time from each run.
	readAhead = 64 * pageSize
)

// ErrCorrupt is returned when a file doesn't hold what was written.
var ErrCorrupt = errors.New("corrupt coin store")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// segFile is a file with one or more runs. It is written once.
type segFile struct {
	id   uint64
	fs   fileSystem
	f    file
	name string
	size int64

	// refs counts the bases that use one of the file's runs.
	refs atomic.Int64

	// obsolete is whether the durable manifest no longer names the file.
	obsolete atomic.Bool
}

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

// discard deletes a file that no base uses.
func (s *segFile) discard() {
	_ = s.f.Close()
	_ = s.fs.Remove(s.name)
}

// run is a sorted sequence of coins that were created below some height. It
// never changes. Which of its coins are spent is stored elsewhere, by position.
type run struct {
	id    uint64
	shard int
	file  *segFile
	off   int64
	n     uint32

	idx rankIndex

	// first has the position of the first coin of every page. A coin with
	// more than one page repeats its position.
	first []uint32
}

// page returns the page of a coin, and the number of pages to read.
func (r *run) page(pos uint32) (uint32, uint32) {
	// The coins are about equally large, so the guess is close.
	n := len(r.first)
	guess := int(uint64(pos) * uint64(n) / uint64(r.n))
	lo, hi, step := guess, guess+1, 1
	for lo > 0 && r.first[lo] > pos {
		hi, lo = lo, max(lo-step, 0)
		step *= 2
	}
	step = 1
	for hi < n && r.first[hi] <= pos {
		lo, hi = hi, min(hi+step, n)
		step *= 2
	}
	last := lo + sort.Search(hi-lo, func(i int) bool {
		return r.first[lo+i] > pos
	}) - 1
	from := last
	for from > 0 && r.first[from-1] == r.first[last] {
		from--
	}

	return uint32(from), uint32(last - from + 1)
}

// readPage reads the page that starts with the coin at position first.
func (r *run) readPage(buf []byte, page, first uint32) ([]byte, int, error) {
	if _, err := r.file.f.ReadAt(buf, r.off+int64(page)*pageSize); err != nil {
		return nil, 0, fmt.Errorf("%s: page %d: %w", r.file.name, page,
			err)
	}
	coins, count, err := openPage(buf, first)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: page %d: %w", r.file.name, page,
			err)
	}

	return coins, count, nil
}

// openPage checks a page and returns its coins.
func openPage(buf []byte, first uint32) ([]byte, int, error) {
	used := int(binary.LittleEndian.Uint16(buf[6:]))
	if used < pageHeader || used > len(buf) ||
		pageSum(buf[:used], first) != binary.LittleEndian.Uint32(buf) {

		return nil, 0, ErrCorrupt
	}

	return buf[pageHeader:used], int(binary.LittleEndian.Uint16(buf[4:])),
		nil
}

// pageSum covers the position too, so that a page at the wrong place is noticed.
func pageSum(page []byte, first uint32) uint32 {
	var pos [4]byte
	binary.LittleEndian.PutUint32(pos[:], first)
	sum := crc32.Update(0, castagnoli, pos[:])

	return crc32.Update(sum, castagnoli, page[4:])
}

// appendCoin encodes a coin the way that pages hold it.
func appendCoin(b []byte, op *wire.OutPoint, value []byte) []byte {
	b = binary.AppendUvarint(b, uint64(len(value)))
	b = append(b, op.Hash[:]...)
	b = binary.AppendUvarint(b, uint64(op.Index))

	return append(b, value...)
}

// nextCoin decodes the first coin of a page's data and returns the rest.
func nextCoin(b []byte, op *wire.OutPoint) (value, rest []byte, err error) {
	size, n := binary.Uvarint(b)
	if n <= 0 || len(b) < n+chainhash.HashSize {
		return nil, nil, ErrCorrupt
	}
	b = b[n:]
	copy(op.Hash[:], b)
	b = b[chainhash.HashSize:]
	index, n := binary.Uvarint(b)
	if n <= 0 || index > 1<<32-1 || size > uint64(len(b)-n) {
		return nil, nil, ErrCorrupt
	}
	op.Index = uint32(index)
	b = b[n:]

	return b[:size:size], b[size:], nil
}

// runWriter writes a run.
type runWriter struct {
	w   *segWriter
	run *run

	// idx is nil if the number isn't known. Then hashes has what it takes to
	// build the index at the end.
	idx    *indexBuilder
	hashes []uint64

	page  []byte
	count int

	// start is the position of the page's first coin.
	start, added uint32
	scratch      []byte
}

// segWriter writes a file that holds runs.
type segWriter struct {
	file *segFile

	// off is the length of the file once buf is written.
	off      int64
	buf      []byte
	unsynced int
}

func newSegWriter(fs fileSystem, id uint64) (*segWriter, error) {
	name := runName(id)
	f, err := fs.Create(name)
	if err != nil {
		return nil, err
	}

	return &segWriter{
		file: &segFile{id: id, fs: fs, f: f, name: name},
	}, nil
}

func (w *segWriter) write(b []byte) error {
	w.buf = append(w.buf, b...)
	w.off += int64(len(b))
	if len(w.buf) < readAhead {
		return nil
	}

	return w.flush()
}

func (w *segWriter) flush() error {
	_, err := w.file.f.WriteAt(w.buf, w.off-int64(len(w.buf)))
	if err != nil {
		return err
	}
	w.unsynced += len(w.buf)
	w.buf = w.buf[:0]
	if w.unsynced < syncEvery {
		return nil
	}
	w.unsynced = 0

	return w.file.f.Sync()
}

// finish makes the file durable. Its directory must still be synced.
func (w *segWriter) finish() error {
	if err := w.flush(); err != nil {
		return err
	}

	w.file.size = w.off

	return w.file.f.Sync()
}

func (w *segWriter) abort() { w.file.discard() }

// begin starts a run of n coins.
func (w *segWriter) begin(id uint64, shard int, n uint32) *runWriter {
	return &runWriter{
		w:    w,
		run:  &run{id: id, shard: shard, file: w.file, off: w.off, n: n},
		idx:  newIndexBuilder(n),
		page: make([]byte, pageHeader, maxValue+2*pageSize),
	}
}

// beginUnsized starts a run of any number of coins. That takes eight bytes of
// memory for each until the end.
func (w *segWriter) beginUnsized(id uint64, shard int) *runWriter {
	r := w.begin(id, shard, 0)
	r.idx = nil

	return r
}

func (r *runWriter) add(hash uint64, op *wire.OutPoint, value []byte) error {
	if len(value) > maxValue {
		return fmt.Errorf("coin %v has %d bytes", op, len(value))
	}
	if r.idx == nil {
		r.hashes = append(r.hashes, hash)
	} else if err := r.idx.add(hash); err != nil {
		return err
	}
	r.scratch = appendCoin(r.scratch[:0], op, value)

	return r.addEncoded(r.scratch)
}

// addEncoded puts a coin on a page. The page before it is written if it is full.
func (r *runWriter) addEncoded(coin []byte) error {
	if r.count > 0 && len(r.page)+len(coin) > pageSize {
		if err := r.flush(); err != nil {
			return err
		}
	}
	r.page = append(r.page, coin...)
	r.count++
	r.added++

	return nil
}

func (r *runWriter) flush() error {
	if r.count == 0 {
		return nil
	}
	used := len(r.page)
	binary.LittleEndian.PutUint16(r.page[4:], uint16(r.count))
	binary.LittleEndian.PutUint16(r.page[6:], uint16(used))
	binary.LittleEndian.PutUint32(r.page, pageSum(r.page, r.start))
	pages := (used + pageSize - 1) / pageSize
	r.page = r.page[:pages*pageSize]
	clear(r.page[used:])
	for range pages {
		r.run.first = append(r.run.first, r.start)
	}
	if err := r.w.write(r.page); err != nil {
		return err
	}
	r.page, r.count, r.start = r.page[:pageHeader], 0, r.added

	return nil
}

// finish writes the index behind the pages.
func (r *runWriter) finish() (*run, error) {
	if err := r.flush(); err != nil {
		return nil, err
	}
	if r.idx == nil {
		r.run.n = r.added
		r.idx = newIndexBuilder(r.added)
		for _, hash := range r.hashes {
			if err := r.idx.add(hash); err != nil {
				return nil, err
			}
		}
		r.hashes = nil
	}
	idx, err := r.idx.finish()
	if err != nil {
		return nil, err
	}
	r.run.idx = idx
	b := make([]byte, 0, idx.size()+4*len(r.run.first)+4+pageSize)
	b = idx.append(b)
	for _, f := range r.run.first {
		b = binary.LittleEndian.AppendUint32(b, f)
	}
	b = binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, castagnoli))

	// The next run starts on a page.
	if rest := len(b) % pageSize; rest > 0 {
		b = append(b, make([]byte, pageSize-rest)...)
	}

	return r.run, r.w.write(b)
}

// openRun reads the index of a run.
func openRun(file *segFile, e runEntry) (*run, error) {
	r := &run{id: e.id, shard: e.shard, file: file, off: e.off, n: e.n}
	size := 8*unaryWords(e.n) + 4*sampleCount(e.n) + int(e.n) +
		4*int(e.pages) + 4
	b := make([]byte, size)
	_, err := file.f.ReadAt(b, e.off+int64(e.pages)*pageSize)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file.name, err)
	}
	body := b[:size-4]
	if crc32.Checksum(body, castagnoli) !=
		binary.LittleEndian.Uint32(b[size-4:]) {

		return nil, fmt.Errorf("%s: index: %w", file.name, ErrCorrupt)
	}
	r.idx, body, err = decodeIndex(body, e.n)
	if err != nil {
		return nil, err
	}
	r.first = make([]uint32, e.pages)
	for i := range r.first {
		r.first[i] = binary.LittleEndian.Uint32(body[4*i:])
	}

	return r, nil
}

// cursor reads a run from its start.
type cursor struct {
	run  *run
	salt coindelta.Salt

	buf      []byte
	from, to uint32 // the pages in buf
	page     uint32 // the next page
	rest     []byte
	left     int

	// pos is the position of the coin that the fields below describe.
	pos   uint32
	next  uint32
	hash  uint64
	op    wire.OutPoint
	value []byte
}

func newCursor(r *run, salt coindelta.Salt) *cursor {
	return &cursor{run: r, salt: salt}
}

// advance goes to the next coin that isn't spent. It returns io.EOF at the end.
func (c *cursor) advance(spent bitmap) error {
	for {
		if c.next == c.run.n {
			return io.EOF
		}
		if c.left == 0 {
			if err := c.nextPage(); err != nil {
				return err
			}
		}
		var err error
		c.value, c.rest, err = nextCoin(c.rest, &c.op)
		if err != nil {
			return fmt.Errorf("%s: %w", c.run.file.name, err)
		}
		c.left--
		c.pos = c.next
		c.next++
		if !spent.has(c.pos) {
			c.hash = c.salt.Hash(&c.op)
			return nil
		}
	}
}

func (c *cursor) nextPage() error {
	pages := uint32(len(c.run.first))
	if c.page >= pages {
		return ErrCorrupt
	}
	end := c.page + 1
	for end < pages && c.run.first[end] == c.run.first[c.page] {
		end++
	}
	if end > c.to {
		c.from = c.page
		c.to = min(max(end, c.from+readAhead/pageSize), pages)
		size := int(c.to-c.from) * pageSize
		if cap(c.buf) < size {
			c.buf = make([]byte, size)
		}
		c.buf = c.buf[:size]
		_, err := c.run.file.f.ReadAt(c.buf,
			c.run.off+int64(c.from)*pageSize)
		if err != nil {
			return fmt.Errorf("%s: %w", c.run.file.name, err)
		}
	}
	rest, count, err := openPage(
		c.buf[int(c.page-c.from)*pageSize:int(end-c.from)*pageSize],
		c.run.first[c.page],
	)
	if err != nil {
		return fmt.Errorf("%s: page %d: %w", c.run.file.name, c.page,
			err)
	}
	c.rest, c.left, c.page = rest, count, end

	return nil
}
