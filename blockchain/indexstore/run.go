// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/bits"
	"sort"

	"github.com/btcsuite/btcd/chainhash/v2"
)

const (
	pageSize = 4096

	// binGroup is the number of bins that share a full offset.
	binGroup = 64

	// firstRead is what a lookup reads of a bin of addresses before it knows
	// how much it needs.
	firstRead = 8192

	groupEntry = 3
	hashEntry  = chainhash.HashSize

	runMagic = "btcdtr\x00\x01"
)

// binTable has the place of every bin of a section.
type binTable struct {
	base []int64
	rel  []uint32
}

func newBinTable(off int64, sizes []uint32) (binTable, int64) {
	t := binTable{
		base: make([]int64, 0, len(sizes)/binGroup+1),
		rel:  make([]uint32, len(sizes)+1),
	}
	for i := range t.rel {
		if i%binGroup == 0 {
			t.base = append(t.base, off)
		}
		t.rel[i] = uint32(off - t.base[i/binGroup])
		if i < len(sizes) {
			off += int64(sizes[i])
		}
	}

	return t, off
}

func (t *binTable) at(i int) int64 {
	return t.base[i/binGroup] + int64(t.rel[i])
}

// layout is what the index at the end of a run starts with.
type layout struct {
	groups, txs    uint32
	keys, postings uint64
	tx, addr       shape

	// The sections follow each other in this order.
	txLen, addrLen int64
}

const layoutSize = 4 + 4 + 8 + 8 + 4 + 8 + 8

// blockInfo locates a block in a run and its data.
type blockInfo struct {
	// end is the first group after the block.
	end uint32

	// size is the length of the serialized block.
	size uint32
}

// run is an index of consecutive blocks. It never changes.
type run struct {
	layout
	src source

	blocks           []blockInfo
	txBins, addrBins binTable

	// groupOff and hashOff are the places of the arrays with the offset of
	// every group in its block, and the hash of every block.
	groupOff, hashOff int64

	// size is the length of the run, and indexOff where the part that is
	// kept in memory starts.
	size, indexOff int64
}

// source is where a run is stored.
type source interface {
	// read returns some bytes. It may use the buffer for them.
	read(off int64, n int, buf []byte) ([]byte, error)

	// checked returns whether the bytes need no checksum.
	checked() bool
}

// memSource is a run in memory.
type memSource []byte

func (m memSource) read(off int64, n int, _ []byte) ([]byte, error) {
	return m[off : off+int64(n)], nil
}

func (m memSource) checked() bool { return true }

// widths returns how many bits groups and slots take.
func (l *layout) widths() (uint, uint) {
	group := uint(0)
	if l.groups > 0 {
		group = uint(bits.Len32(l.groups - 1))
	}

	return group, group + groupBits
}

// paged returns the size of an array of n entries that is split into pages, each
// with a checksum at its end.
func paged(n, entry int) int64 {
	perPage := (pageSize - 4) / entry
	return int64((n+perPage-1)/perPage) * pageSize
}

// pageWriter writes such an array without holding all of it.
type pageWriter struct {
	put  func([]byte) error
	full int // the bytes of the entries in a page
	page []byte
}

func newPageWriter(entry int, put func([]byte) error) *pageWriter {
	return &pageWriter{
		put: put, full: (pageSize - 4) / entry * entry,
		page: make([]byte, 0, pageSize),
	}
}

// add takes some more entries.
func (w *pageWriter) add(entries []byte) error {
	for len(entries) > 0 {
		n := min(w.full-len(w.page), len(entries))
		w.page = append(w.page, entries[:n]...)
		entries = entries[n:]
		if len(w.page) == w.full {
			if err := w.flush(); err != nil {
				return err
			}
		}
	}

	return nil
}

// flush writes the last page, if it has any entries.
func (w *pageWriter) flush() error {
	if len(w.page) == 0 {
		return nil
	}
	n := len(w.page)
	b := w.page[:pageSize]
	clear(b[n:])
	binary.LittleEndian.PutUint32(b[pageSize-4:],
		crc32.Checksum(b[:pageSize-4], castagnoli))
	w.page = b[:0]

	return w.put(b)
}

// readPaged calls f with some consecutive entries of an array.
func (r *run) readPaged(off int64, entry, from, to int,
	f func([]byte) error) error {
	perPage := (pageSize - 4) / entry
	for from < to {
		page := from / perPage
		end := min(to, (page+1)*perPage)
		b, err := r.src.read(off+int64(page)*pageSize, pageSize, nil)
		if err != nil {
			return err
		}
		if !r.src.checked() && crc32.Checksum(b[:pageSize-4],
			castagnoli) != binary.LittleEndian.Uint32(b[pageSize-4:]) {

			return ErrCorrupt
		}
		err = f(b[(from-page*perPage)*entry : (end-page*perPage)*entry])
		if err != nil {
			return err
		}
		from = end
	}

	return nil
}

// groupsOf returns the number of groups of the first blocks.
func (r *run) groupsOf(blocks int32) uint32 {
	if blocks == 0 {
		return 0
	}

	return r.blocks[blocks-1].end
}

func (r *run) blockHash(i int32) (h chainhash.Hash, err error) {
	err = r.readPaged(r.hashOff, hashEntry, int(i), int(i)+1,
		func(b []byte) error {
			copy(h[:], b)
			return nil
		})

	return h, err
}

// place is where a group is: a block of the run, and a part of its data.
type place struct {
	block    int32
	off, end uint32
}

func (r *run) placeOf(group uint32) (place, error) {
	block := sort.Search(len(r.blocks), func(i int) bool {
		return r.blocks[i].end > group
	})
	if block == len(r.blocks) {
		return place{}, ErrCorrupt
	}
	p := place{block: int32(block), end: r.blocks[block].size}
	offs := make([]uint32, 0, 2)
	last := group+1 == r.blocks[block].end
	to := int(group) + 2
	if last {
		to--
	}
	err := r.readPaged(r.groupOff, groupEntry, int(group), to,
		func(b []byte) error {
			for ; len(b) > 0; b = b[groupEntry:] {
				offs = append(offs, uint32(b[0])|
					uint32(b[1])<<8|uint32(b[2])<<16)
			}

			return nil
		})
	if err != nil {
		return place{}, err
	}
	p.off = offs[0]
	if !last {
		p.end = offs[1]
	}
	if p.off >= p.end {
		return place{}, ErrCorrupt
	}

	return p, nil
}

// findTx returns the groups that may have a transaction.
func (r *run) findTx(hash uint64, buf []byte) ([]uint32, error) {
	if r.txs == 0 {
		return nil, nil
	}
	bin := r.tx.binOf(hash)
	off := r.txBins.at(bin)
	n := int(r.txBins.at(bin+1) - off)
	if n == 0 {
		return nil, nil
	}
	b, err := r.src.read(off, n, buf)
	if err != nil {
		return nil, err
	}
	if !r.src.checked() && !sealed(b) {
		return nil, ErrCorrupt
	}
	width, _ := r.widths()

	return findTx(b, r.tx, width, hash, nil)
}

// findAddr returns the list of an address. Its offset counts from the start of
// the run.
func (r *run) findAddr(h AddrHash, buf []byte) (list, error) {
	if r.keys == 0 {
		return list{}, nil
	}
	bin := r.addr.binOf(h.high)
	off := r.addrBins.at(bin)
	n := int(r.addrBins.at(bin+1) - off)
	if n == 0 {
		return list{}, nil
	}
	b, err := r.src.read(off, min(n, firstRead), buf)
	if err != nil {
		return list{}, err
	}
	if length := addrBinLen(b); length > len(b) && length <= n {
		b, err = r.src.read(off, length, nil)
		if err != nil {
			return list{}, err
		}
	} else if length < addrBinHeader || length > len(b) {
		return list{}, ErrCorrupt
	} else {
		b = b[:length]
	}
	if !r.src.checked() && !sealed(b) {
		return list{}, ErrCorrupt
	}
	_, width := r.widths()
	l, err := findAddr(b, r.addr, width, h)
	if err != nil {
		return list{}, err
	}
	if l.count > longBlock {
		if l.off+l.size > n || l.size < longBlocks(l.count)*longEntry {
			return list{}, ErrCorrupt
		}
		l.off += int(off)
	}

	return l, nil
}

// countBelow returns how many slots of a list are below a limit.
func (r *run) countBelow(l *list, limit uint32) (int, error) {
	if l.count <= longBlock {
		return sort.Search(len(l.slots), func(i int) bool {
			return l.slots[i] >= limit
		}), nil
	}
	blocks := longBlocks(l.count)
	table, err := r.src.read(int64(l.off), blocks*longEntry, nil)
	if err != nil {
		return 0, err
	}
	at := sort.Search(blocks, func(i int) bool {
		return binary.LittleEndian.Uint32(table[i*longEntry:]) >= limit
	}) - 1
	if at < 0 {
		return 0, nil
	}
	from := at * longBlock
	slots, err := r.slots(l, from, min(from+longBlock, l.count))
	if err != nil {
		return 0, err
	}

	return from + sort.Search(len(slots), func(i int) bool {
		return slots[i] >= limit
	}), nil
}

// slots returns a part of a list.
func (r *run) slots(l *list, from, to int) ([]uint32, error) {
	if from >= to {
		return nil, nil
	}
	if l.count <= longBlock {
		return l.slots[from:to], nil
	}
	blocks := longBlocks(l.count)
	first, end := from/longBlock, longBlocks(to)
	entries := min(end+1, blocks) - first
	table, err := r.src.read(int64(l.off+first*longEntry),
		entries*longEntry, nil)
	if err != nil {
		return nil, err
	}
	base := int(binary.LittleEndian.Uint32(table[4:]))
	stop := l.size - blocks*longEntry
	if entries > end-first {
		stop = int(binary.LittleEndian.Uint32(
			table[(entries-1)*longEntry+4:]))
	}
	if base > stop || stop > l.size {
		return nil, ErrCorrupt
	}
	data, err := r.src.read(int64(l.off+blocks*longEntry+base), stop-base,
		nil)
	if err != nil {
		return nil, err
	}
	out, err := readLong(l.count, first, end, table, data, base, nil)
	if err != nil {
		return nil, err
	}

	return out[from-first*longBlock : to-first*longBlock], nil
}

// appendIndex encodes the part of a run that is kept in memory.
func appendIndex(b []byte, l *layout, blocks []blockInfo,
	txSizes, addrSizes []uint32) []byte {

	le := binary.LittleEndian
	start := len(b)
	b = le.AppendUint32(b, l.groups)
	b = le.AppendUint32(b, l.txs)
	b = le.AppendUint64(b, l.keys)
	b = le.AppendUint64(b, l.postings)
	b = append(b, l.tx.bin, l.tx.bucket, l.addr.bin, l.addr.bucket)
	b = le.AppendUint64(b, uint64(l.txLen))
	b = le.AppendUint64(b, uint64(l.addrLen))
	for _, info := range blocks {
		b = le.AppendUint32(b, info.end)
		b = le.AppendUint32(b, info.size)
	}
	for _, sizes := range [][]uint32{txSizes, addrSizes} {
		for _, n := range sizes {
			b = le.AppendUint32(b, n)
		}
	}
	b = append(b, runMagic...)

	return le.AppendUint32(b, crc32.Checksum(b[start:], castagnoli))
}

// openRun reads the index of a run that has some number of blocks.
func openRun(src source, size, indexOff int64, blocks int32) (*run, error) {
	n := size - indexOff
	if indexOff < 0 || n < layoutSize+int64(blocks)*8+12 || n > 1<<33 {
		return nil, ErrCorrupt
	}
	b, err := src.read(indexOff, int(n), nil)
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	if !src.checked() && crc32.Checksum(b[:n-4], castagnoli) !=
		le.Uint32(b[n-4:]) || string(b[n-12:n-4]) != runMagic {

		return nil, fmt.Errorf("index of a run: %w", ErrCorrupt)
	}
	r := &run{src: src, size: size, indexOff: indexOff}
	r.groups, r.txs = le.Uint32(b), le.Uint32(b[4:])
	r.keys, r.postings = le.Uint64(b[8:]), le.Uint64(b[16:])
	r.tx = shape{b[24], b[25]}
	r.addr = shape{b[26], b[27]}
	r.txLen, r.addrLen = int64(le.Uint64(b[28:])), int64(le.Uint64(b[36:]))
	b = b[layoutSize : n-12]
	if !r.tx.valid(txHashBits) || !r.addr.valid(64) || int64(len(b)) !=
		8*int64(blocks)+4*int64(r.tx.bins()+r.addr.bins()) {

		return nil, ErrCorrupt
	}
	r.blocks = make([]blockInfo, blocks)
	for i := range r.blocks {
		r.blocks[i] = blockInfo{le.Uint32(b), le.Uint32(b[4:])}
		b = b[8:]
	}
	sizes := func(n int) []uint32 {
		out := make([]uint32, n)
		for i := range out {
			out[i] = le.Uint32(b[4*i:])
		}
		b = b[4*n:]

		return out
	}
	var end int64
	r.txBins, end = newBinTable(0, sizes(r.tx.bins()))
	r.addrBins, r.groupOff = newBinTable(end, sizes(r.addr.bins()))
	r.hashOff = r.groupOff + paged(int(r.groups), groupEntry)
	if end != r.txLen || r.groupOff != end+r.addrLen ||
		r.groupsOf(blocks) != r.groups ||
		r.hashOff+paged(int(blocks), hashEntry) != indexOff {

		return nil, ErrCorrupt
	}

	return r, nil
}

// memory returns about how much memory the run takes.
func (r *run) memory() int64 {
	n := int64(len(r.blocks))*8 + int64(len(r.txBins.rel)+
		len(r.addrBins.rel))*4 + int64(len(r.txBins.base)+
		len(r.addrBins.base))*8
	if r.src.checked() {
		n += r.size
	}

	return n
}
