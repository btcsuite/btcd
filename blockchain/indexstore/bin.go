// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math/bits"
)

// ErrCorrupt is returned when a file doesn't hold what was written.
var ErrCorrupt = errors.New("corrupt transaction index")

var errTooLarge = errors.New("too many entries with similar hashes")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// The entries of a run are sorted by their hashes, which are uniform. So the
// leading bits of a hash name a bin, which is what a lookup reads. The bits after
// those name a bucket in the bin, and only the rest, the tag, is stored.
//
// A bin starts with the size of every bucket in unary: a one for each entry and a
// zero at the end. There are one to two buckets for each entry, so this takes two
// to three bits.

// shape says how the hashes of a section are split up.
type shape struct {
	// bin is the number of bits that name the bin, and bucket the number of
	// those that name the bucket.
	bin, bucket uint8
}

const (
	txBucketBits   = 9
	addrBucketBits = 8
)

// newShape returns the shape for up to n entries, of which a bin has up to
// 1<<bucketBits on average.
func newShape(n uint64, bucketBits uint8) shape {
	prefix := uint8(0)
	if n > 1 {
		prefix = uint8(bits.Len64(n - 1))
	}
	bucket := min(prefix, bucketBits)

	return shape{prefix - bucket, bucket}
}

func (s shape) prefix() uint       { return uint(s.bin) + uint(s.bucket) }
func (s shape) bins() int          { return 1 << s.bin }
func (s shape) binOf(h uint64) int { return int(h >> (64 - uint(s.bin))) }

func (s shape) bucketOf(h uint64) uint32 {
	return uint32(h << s.bin >> (64 - uint(s.bucket)))
}

// valid returns whether the numbers make sense for hashes of some length.
func (s shape) valid(hashBits uint) bool {
	return s.bin <= 32 && s.bucket <= 16 && s.prefix() <= hashBits
}

// writeSizes writes the size of every bucket. The hashes are those of one bin.
func (s shape) writeSizes(w *bitWriter, n int, hash func(int) uint64) {
	at := uint32(0)
	for i := range n {
		for bucket := s.bucketOf(hash(i)); at < bucket; at++ {
			w.write(0, 1)
		}
		w.write(1, 1)
	}
	for ; at < 1<<s.bucket; at++ {
		w.write(0, 1)
	}
}

// findBucket returns which entries are in a bucket, and is given the sizes.
func findBucket(b []byte, bucket uint32) (from, to int) {
	// Find the end of the bucket before it.
	pos, skip := uint(0), int(bucket)
	for skip > 0 {
		word := ^peek(b, pos)
		if pos >= uint(len(b))*8 {
			return 0, 0
		}
		if c := bits.OnesCount64(word); c < skip {
			skip -= c
			pos += 64
			continue
		}
		for ; skip > 1; skip-- {
			word &= word - 1
		}
		pos += uint(bits.TrailingZeros64(word)) + 1
		skip = 0
	}
	from = int(pos) - int(bucket)
	to = from
	for {
		c := bits.TrailingZeros64(^peek(b, pos))
		to += c
		pos += uint(c)
		if c < 57 {
			return from, to
		}
	}
}

// buckets calls f with the bucket of every entry in order.
func (s shape) buckets(b []byte, n int, f func(i int, bucket uint64)) bool {
	bucket, i := uint64(0), 0
	for at := 0; i < n; at += 8 {
		if at >= len(b) {
			return false
		}
		word := peek(b, uint(at)*8)
		for left := 64; left > 0 && i < n; {
			zeros := min(bits.TrailingZeros64(word), left)
			bucket += uint64(zeros)
			word >>= zeros
			if left -= zeros; left == 0 {
				break
			}
			f(i, bucket)
			i++
			word >>= 1
			left--
		}
	}

	return bucket < 1<<s.bucket
}

// A bin of transactions is a checksum, the number of entries, the bucket sizes,
// and for each entry its tag and group.
const txBinHeader = 4 + 2

func (s shape) sizesLen(n int) int { return (n + 1<<s.bucket + 7) / 8 }

func seal(b []byte) {
	binary.LittleEndian.PutUint32(b, crc32.Checksum(b[4:], castagnoli))
}

func sealed(b []byte) bool {
	return len(b) >= 4 && binary.LittleEndian.Uint32(b) ==
		crc32.Checksum(b[4:], castagnoli)
}

// appendTxBin encodes the sorted entries of one bin.
func appendTxBin(b []byte, s shape, width uint, in []txEntry) ([]byte, error) {
	if len(in) == 0 {
		return b, nil
	}
	if len(in) > 1<<16-1 {
		return nil, errTooLarge
	}
	start := len(b)
	b = append(b, 0, 0, 0, 0)
	w := &bitWriter{b: binary.LittleEndian.AppendUint16(b, uint16(len(in)))}
	s.writeSizes(w, len(in), func(i int) uint64 { return in[i].hash })
	w.align()
	tag := txHashBits - s.prefix()
	for _, e := range in {
		w.write(e.hash<<s.prefix()>>(64-tag)|uint64(e.group)<<tag,
			tag+width)
	}
	w.align()
	seal(w.b[start:])

	return w.b, nil
}

// openTxBin returns the number of entries of a bin, their bucket sizes, and the
// rest.
func openTxBin(b []byte, s shape, width uint) (int, []byte, []byte, error) {
	if len(b) == 0 {
		return 0, nil, nil, nil
	}
	if len(b) < txBinHeader {
		return 0, nil, nil, ErrCorrupt
	}
	n := int(binary.LittleEndian.Uint16(b[4:]))
	b = b[txBinHeader:]
	sizes := s.sizesLen(n)
	entry := int(txHashBits - s.prefix() + width)
	if len(b) != sizes+(n*entry+7)/8 {
		return 0, nil, nil, ErrCorrupt
	}

	return n, b[:sizes], b[sizes:], nil
}

// findTx appends the groups that may have a transaction, in their order.
func findTx(b []byte, s shape, width uint, hash uint64, to []uint32) ([]uint32,
	error) {

	n, sizes, rest, err := openTxBin(b, s, width)
	if n == 0 || err != nil {
		return to, err
	}
	from, end := findBucket(sizes, s.bucketOf(hash))
	if end > n {
		return nil, ErrCorrupt
	}
	tag := txHashBits - s.prefix()
	want := hash << s.prefix() >> (64 - tag)
	for i := from; i < end; i++ {
		v := peek(rest, uint(i)*(tag+width))
		if v&(1<<tag-1) == want {
			to = append(to, uint32(v>>tag&(1<<width-1)))
		}
	}

	return to, nil
}

// readTxBin appends all entries of a bin whose group is below a limit.
func readTxBin(b []byte, s shape, width uint, bin int, limit, shift uint32,
	to []txEntry) ([]txEntry, error) {

	n, sizes, rest, err := openTxBin(b, s, width)
	if n == 0 || err != nil {
		return to, err
	}
	tag := txHashBits - s.prefix()
	high := uint64(bin) << (64 - uint(s.bin))
	ok := s.buckets(sizes, n, func(i int, bucket uint64) {
		v := peek(rest, uint(i)*(tag+width))
		group := uint32(v >> tag & (1<<width - 1))
		if group < limit {
			to = append(to, txEntry{
				high | bucket<<(64-s.prefix()) |
					v&(1<<tag-1)<<(64-txHashBits),
				group + shift,
			})
		}
	})
	if !ok {
		return nil, ErrCorrupt
	}

	return to, nil
}

// A bin of addresses is a checksum, the number of addresses, the length of the
// part that the checksum covers, the bucket sizes, all tags, and all lists. A list
// starts with its length. A short one follows at once: the first slot and the
// distances between them. Of a long one, only the place is there.
//
// The long lists are behind that part. They consist of blocks of longBlock
// slots, so that any part of a list can be read without the rest, and start with
// a table that has an entry for each block.
const (
	addrBinHeader = 4 + 2 + 4
	longBlock     = 128
	longEntry     = 4 + 4 + 4 // the first slot, the offset and the checksum
)

func writeSlots(w *bitWriter, slots []posting) {
	for i := 1; i < len(slots); i++ {
		w.writeGap(slots[i].slot - slots[i-1].slot)
	}
}

func longSum(first uint32, data []byte) uint32 {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], first)

	return crc32.Update(crc32.Checksum(b[:], castagnoli), castagnoli, data)
}

func appendLong(b []byte, list []posting) []byte {
	table := len(b)
	b = append(b, make([]byte, longBlocks(len(list))*longEntry)...)
	data := len(b)
	for at := table; len(list) > 0; at += longEntry {
		part := list[:min(longBlock, len(list))]
		list = list[len(part):]
		start := len(b)
		w := bitWriter{b: b}
		writeSlots(&w, part)
		w.align()
		b = w.b
		binary.LittleEndian.PutUint32(b[at:], part[0].slot)
		binary.LittleEndian.PutUint32(b[at+4:], uint32(start-data))
		binary.LittleEndian.PutUint32(b[at+8:],
			longSum(part[0].slot, b[start:]))
	}

	return b
}

func longBlocks(n int) int { return (n + longBlock - 1) / longBlock }

// appendAddrBin encodes the sorted postings of one bin. None is there twice.
func appendAddrBin(b []byte, s shape, width uint, in []posting) ([]byte, int,
	error) {

	if len(in) == 0 {
		return b, 0, nil
	}
	starts := make([]int, 0, 1<<s.bucket+1)
	for i := range in {
		if i == 0 || in[i].AddrHash != in[i-1].AddrHash {
			starts = append(starts, i)
		}
	}
	n := len(starts)
	if n > 1<<16-1 {
		return nil, 0, errTooLarge
	}
	start := len(b)
	b = append(b, make([]byte, addrBinHeader)...)
	binary.LittleEndian.PutUint16(b[start+4:], uint16(n))
	w := &bitWriter{b: b}
	s.writeSizes(w, n, func(i int) uint64 { return in[starts[i]].high })
	w.align()
	tag := 64 - s.prefix()
	for _, i := range starts {
		w.writeWide(in[i].high&(1<<tag-1), tag)
		w.write(uint64(in[i].low), 16)
	}
	var long []byte
	for k, i := range starts {
		end := len(in)
		if k+1 < n {
			end = starts[k+1]
		}
		list := in[i:end]
		w.writeCount(uint32(len(list)))
		if len(list) <= longBlock {
			w.write(uint64(list[0].slot), width)
			writeSlots(w, list)
			continue
		}
		at := len(long)
		long = appendLong(long, list)
		if len(long) > 1<<32-1 {
			return nil, 0, errTooLarge
		}
		w.write(uint64(at), 32)
		w.write(uint64(len(long)-at), 32)
	}
	w.align()
	b = w.b
	binary.LittleEndian.PutUint32(b[start+6:], uint32(len(b)-start))
	seal(b[start:])

	return append(b, long...), n, nil
}

// list is what a bin says about an address.
type list struct {
	count int

	// visible is how many of them count, which are the first ones.
	visible int

	// slots has all of a short list.
	slots []uint32

	// off and size locate a long list, counted from the start of the bin.
	off, size int
}

type addrBin struct {
	n           int
	sizes, tags []byte
	lists       bitReader
	length      int
}

// addrBinLen returns the length of the part of a bin that has everything but the
// long lists.
func addrBinLen(b []byte) int {
	if len(b) < addrBinHeader {
		return -1
	}

	return int(binary.LittleEndian.Uint32(b[6:]))
}

func openAddrBin(b []byte, s shape) (addrBin, error) {
	length := addrBinLen(b)
	if length < addrBinHeader || length > len(b) {
		return addrBin{}, ErrCorrupt
	}
	n := int(binary.LittleEndian.Uint16(b[4:]))
	sizes := s.sizesLen(n)
	body := b[addrBinHeader:length]
	tags := n * int(80-s.prefix())
	if len(body) < sizes+(tags+7)/8 {
		return addrBin{}, ErrCorrupt
	}

	return addrBin{
		n: n, sizes: body[:sizes], tags: body[sizes:],
		lists:  bitReader{b: body[sizes:], pos: uint(tags)},
		length: length,
	}, nil
}

func (a *addrBin) tag(s shape, i int) (uint64, uint16) {
	tag := 64 - s.prefix()
	r := bitReader{b: a.tags, pos: uint(i) * (tag + 16)}

	return r.readWide(tag), uint16(r.read(16))
}

// next reads the next list, or skips it.
func (a *addrBin) next(width uint, keep bool) list {
	l := list{count: int(a.lists.readCount())}
	if l.count > longBlock {
		l.off = a.length + int(a.lists.read(32))
		l.size = int(a.lists.read(32))

		return l
	}
	slot := uint32(a.lists.read(width))
	if keep {
		l.slots = append(make([]uint32, 0, l.count), slot)
	}
	for range l.count - 1 {
		slot += a.lists.readGap()
		if keep {
			l.slots = append(l.slots, slot)
		}
	}

	return l
}

// findAddr returns what a bin says about an address.
func findAddr(b []byte, s shape, width uint, h AddrHash) (list, error) {
	a, err := openAddrBin(b, s)
	if err != nil {
		return list{}, err
	}
	from, to := findBucket(a.sizes, s.bucketOf(h.high))
	if to > a.n {
		return list{}, ErrCorrupt
	}
	for i := from; i < to; i++ {
		high, low := a.tag(s, i)
		if high != h.high&(1<<(64-s.prefix())-1) || low != h.low {
			continue
		}
		for range i {
			a.next(width, false)
		}
		l := a.next(width, true)
		if a.lists.over {
			return list{}, ErrCorrupt
		}

		return l, nil
	}

	return list{}, nil
}

// readLong decodes the blocks from one to another of a long list. The table has
// the entries of those and, unless it is the last block, the one after them.
func readLong(count, from, to int, table, data []byte, base int,
	out []uint32) ([]uint32, error) {

	le := binary.LittleEndian
	for i := from; i < to; i++ {
		e := table[(i-from)*longEntry:]
		first, start := le.Uint32(e), int(le.Uint32(e[4:]))-base
		end := len(data)
		if i+1 < to {
			end = int(le.Uint32(e[longEntry+4:])) - base
		}
		if start < 0 || end < start || end > len(data) ||
			longSum(first, data[start:end]) != le.Uint32(e[8:]) {

			return nil, ErrCorrupt
		}
		out = append(out, first)
		r := bitReader{b: data[start:end]}
		for range min(longBlock, count-i*longBlock) - 1 {
			first += r.readGap()
			out = append(out, first)
		}
		if r.over {
			return nil, ErrCorrupt
		}
	}

	return out, nil
}

// readAddrBin appends all postings of a bin whose slot is below a limit.
func readAddrBin(b []byte, s shape, width uint, bin int, limit, shift uint32,
	to []posting) ([]posting, error) {

	if len(b) == 0 {
		return to, nil
	}
	a, err := openAddrBin(b, s)
	if err != nil || !sealed(b[:a.length]) {
		return nil, ErrCorrupt
	}
	high := uint64(bin) << (64 - uint(s.bin))
	var slots []uint32
	ok := s.buckets(a.sizes, a.n, func(i int, bucket uint64) {
		rest, low := a.tag(s, i)
		h := AddrHash{high | bucket<<(64-s.prefix()) | rest, low}
		count := int(a.lists.readCount())
		if count <= longBlock {
			slot := uint32(a.lists.read(width))
			for k := range count {
				if k > 0 {
					slot += a.lists.readGap()
				}
				if slot < limit {
					to = append(to, posting{h, slot + shift})
				}
			}

			return
		}
		off := a.length + int(a.lists.read(32))
		size := int(a.lists.read(32))
		blocks := longBlocks(count)
		if off+size > len(b) || size < blocks*longEntry {
			err = ErrCorrupt
			return
		}
		part := b[off : off+size]
		var e error
		slots, e = readLong(count, 0, blocks, part,
			part[blocks*longEntry:], 0, slots[:0])
		if e != nil {
			err = e
			return
		}
		for _, slot := range slots {
			if slot < limit {
				to = append(to, posting{h, slot + shift})
			}
		}
	})
	if !ok || a.lists.over {
		err = ErrCorrupt
	}

	return to, err
}
