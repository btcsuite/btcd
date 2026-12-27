// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package gcs

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math/bits"
	"slices"
	"sync"

	"github.com/aead/siphash"
)

// maxInsertion is the number of items in a bucket up to which insertion sort is
// used.
const maxInsertion = 32

// hashedItem is the hash of an item before it is reduced, and its position in the
// input.
type hashedItem struct {
	hash uint64
	item uint32
}

// setScratch has the memory that hashSet needs. It is used again.
type setScratch struct {
	items, sorted []hashedItem
	ends          []uint32
	hashes        []uint64
}

var setScratches = sync.Pool{New: func() any { return new(setScratch) }}

// resize returns a slice of length n with any content, in the memory of s if that
// is large enough.
func resize[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n+n/4)[:n]
	}

	return s[:n]
}

// hashSet returns the sorted hashes of the items. If unique is set, equal items
// count once. Different items with the same hash always count separately. The
// result is only valid until s is used again.
//
// The hashes are evenly distributed, so putting them into about as many buckets as
// there are items, by their first bits, leaves next to nothing to sort. It also
// puts equal items next to each other, which takes the place of a hash table.
func (s *setScratch) hashSet(key *[KeySize]byte, data [][]byte,
	unique bool) []uint64 {

	n := len(data)
	width := max(bits.Len(uint(n))-1, 1)
	shift := 64 - width
	s.items, s.sorted = resize(s.items, n), resize(s.sorted, n)
	s.ends = resize(s.ends, 1<<width)
	clear(s.ends)

	items, sorted, ends := s.items, s.sorted, s.ends
	for i, d := range data {
		h := siphash.Sum64(d, key)
		items[i] = hashedItem{hash: h, item: uint32(i)}
		ends[h>>shift]++
	}

	// Each count becomes the start of the bucket, and filling the bucket moves
	// that to the end.
	start := uint32(0)
	for i, count := range ends {
		ends[i] = start
		start += count
	}
	for _, it := range items {
		b := &ends[it.hash>>shift]
		sorted[*b] = it
		*b++
	}

	start = 0
	for _, end := range ends {
		sortBucket(sorted[start:end])
		start = end
	}

	s.hashes = resize(s.hashes, n)[:0]
	for i := 0; i < n; {
		// All items with the same hash are next to each other.
		run := i + 1
		for run < n && sorted[run].hash == sorted[i].hash {
			run++
		}
		same := sorted[i:run]
		if unique && len(same) > 1 {
			same = distinct(same, data)
		}
		for _, it := range same {
			s.hashes = append(s.hashes, it.hash)
		}
		i = run
	}

	return s.hashes
}

// sortBucket sorts items by their hash.
func sortBucket(items []hashedItem) {
	// Only many equal items make a large bucket.
	if len(items) > maxInsertion {
		slices.SortFunc(items, func(a, b hashedItem) int {
			return cmp.Compare(a.hash, b.hash)
		})

		return
	}
	for i := 1; i < len(items); i++ {
		it := items[i]
		j := i
		for ; j > 0 && items[j-1].hash > it.hash; j-- {
			items[j] = items[j-1]
		}
		items[j] = it
	}
}

// distinct moves one of each group of equal items to the front, and returns these.
func distinct(items []hashedItem, data [][]byte) []hashedItem {
	kept := items[:1]
next:
	for _, it := range items[1:] {
		for _, k := range kept {
			if bytes.Equal(data[it.item], data[k.item]) {
				continue next
			}
		}
		kept = append(kept, it)
	}

	return kept
}

// encode returns the Golomb-Rice code of the sorted hashes, reduced to the range
// below modulus. Reducing them keeps their order.
func encode(hashes []uint64, p uint8, modulus uint64) []byte {
	// The quotients add up to at most the largest value divided by 2^p, and
	// the last 8 bytes leave room to always write whole words.
	size := (uint64(len(hashes))*(uint64(p)+1)+(modulus>>p))/8 + 1
	out := make([]byte, size+8)

	// The first used bits of word come after the pos bytes in out. There are
	// always less than 8 between codes.
	var (
		word, last uint64
		used, pos  uint
	)
	put := func(code uint64, length uint) {
		word |= code << (64 - used - length)
		used += length
		binary.BigEndian.PutUint64(out[pos:], word)
		pos += used / 8
		word <<= used &^ 7
		used %= 8
	}
	for _, h := range hashes {
		value, _ := bits.Mul64(h, modulus)
		delta := value - last
		last = value

		// The quotient is in unary, as ones with a zero after them.
		quotient := delta >> p
		for ; quotient > 16; quotient -= 16 {
			put(1<<16-1, 16)
		}
		code := (uint64(1)<<quotient-1)<<(p+1) | delta&(1<<p-1)
		put(code, uint(quotient)+1+uint(p))
	}

	return out[:pos+(used+7)/8]
}

// buildFilter returns the filter of the items. If unique is set, equal items count
// once.
func buildFilter(p uint8, m uint64, key *[KeySize]byte, data [][]byte,
	unique bool) (*Filter, error) {

	if uint64(len(data)) >= (1 << 32) {
		return nil, ErrNTooBig
	}
	if p > 32 {
		return nil, ErrPTooBig
	}
	if len(data) == 0 {
		return &Filter{p: p}, nil
	}

	s := setScratches.Get().(*setScratch)
	defer setScratches.Put(s)
	hashes := s.hashSet(key, data, unique)
	f := &Filter{
		n: uint32(len(hashes)), p: p, modulusNP: uint64(len(hashes)) * m,
	}
	f.filterData = encode(hashes, p, f.modulusNP)

	return f, nil
}

// BuildUniqueGCSFilter is like BuildGCSFilter, but data may have the same item more
// than once. The filter has it once.
func BuildUniqueGCSFilter(p uint8, m uint64, key [KeySize]byte,
	data [][]byte) (*Filter, error) {

	return buildFilter(p, m, &key, data, true)
}
