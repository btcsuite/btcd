// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
)

const (
	// groupBuckets is the number of buckets that share a sample.
	groupBuckets = 64

	// maxRunCoins keeps bit positions within 32 bits.
	maxRunCoins = 1 << 31
)

// errOrder is returned when an index gets hashes that aren't sorted.
var errOrder = errors.New("hashes out of order")

// rankIndex tells which positions of a sorted run may hold a hash. It is a
// filter and an index at once: a run is sorted by a uniform hash, so the leading
// bits of the hash name one of as many buckets as there are coins, and eight more
// bits tell the coins of a bucket apart. A lookup of a coin that isn't in the run
// comes back empty 255 times out of 256, and one of a coin that is there comes
// back with its exact position.
//
// The size of each bucket is stored in unary: a one for every coin and a zero at
// its end. That takes two bits a coin, the tag eight, and the samples half a bit.
type rankIndex struct {
	n uint32

	// unary holds the bucket sizes, lowest bit first.
	unary []uint64

	// samples has the position in unary of every 64th bucket.
	samples []uint32

	// tags has the tag of every coin, in the order of the run.
	tags []uint8
}

// place returns the bucket of a hash and its tag. Both together grow with the
// hash.
func place(hash uint64, n uint32) (uint32, uint8) {
	bucket, rest := bits.Mul64(hash<<shardBits, uint64(n))

	return uint32(bucket), uint8(rest >> 56)
}

// indexBuilder builds a rankIndex from hashes that arrive in order.
type indexBuilder struct {
	idx    rankIndex
	added  uint32
	bucket uint32
	last   uint64
}

func newIndexBuilder(n uint32) *indexBuilder {
	return &indexBuilder{idx: rankIndex{
		n:       n,
		unary:   make([]uint64, unaryWords(n)),
		samples: make([]uint32, sampleCount(n)),
		tags:    make([]uint8, n),
	}}
}

func unaryWords(n uint32) int { return int((2*uint64(n) + 63) / 64) }
func sampleCount(n uint32) int {
	return int((uint64(n) + groupBuckets - 1) / groupBuckets)
}

func (b *indexBuilder) add(hash uint64) error {
	if b.added == b.idx.n || hash < b.last {
		return errOrder
	}
	b.last = hash
	bucket, tag := place(hash, b.idx.n)
	b.advance(bucket)
	pos := uint64(b.added) + uint64(bucket)
	b.idx.unary[pos/64] |= 1 << (pos % 64)
	b.idx.tags[b.added] = tag
	b.added++

	return nil
}

// advance ends all buckets below the given one.
func (b *indexBuilder) advance(bucket uint32) {
	for b.bucket < bucket {
		b.bucket++
		if b.bucket%groupBuckets == 0 && b.bucket < b.idx.n {
			b.idx.samples[b.bucket/groupBuckets] = b.added + b.bucket
		}
	}
}

func (b *indexBuilder) finish() (rankIndex, error) {
	if b.added != b.idx.n {
		return rankIndex{}, fmt.Errorf("index has %d of %d coins",
			b.added, b.idx.n)
	}
	if b.idx.n > 0 {
		b.advance(b.idx.n - 1)
	}

	return b.idx, nil
}

// find returns the range of positions whose coins have the bucket and the tag of
// a hash.
func (r *rankIndex) find(hash uint64) (uint32, uint32) {
	if r.n == 0 {
		return 0, 0
	}
	bucket, tag := place(hash, r.n)
	pos := r.samples[bucket/groupBuckets]

	// Skip the ends of the other buckets of the group.
	if skip := int(bucket % groupBuckets); skip > 0 {
		word := pos / 64
		zeros := ^r.unary[word] >> (pos % 64) << (pos % 64)
		for {
			c := bits.OnesCount64(zeros)
			if c >= skip {
				break
			}
			skip -= c
			word++
			zeros = ^r.unary[word]
		}
		pos = word*64 + uint32(selectBit(zeros, skip)) + 1
	}

	// Every position before this one is a coin or one of the bucket ends.
	from := pos - bucket
	to := from
	for ; r.isCoin(pos) && r.tags[to] <= tag; pos++ {
		if r.tags[to] < tag {
			from++
		}
		to++
	}

	return from, to
}

func (r *rankIndex) isCoin(pos uint32) bool {
	return int(pos/64) < len(r.unary) && r.unary[pos/64]>>(pos%64)&1 != 0
}

// selectBit returns the position of the k-th set bit, counted from one.
func selectBit(w uint64, k int) int {
	base := 0
	for {
		c := bits.OnesCount8(uint8(w))
		if c >= k {
			break
		}
		k -= c
		w >>= 8
		base += 8
	}
	for ; k > 1; k-- {
		w &= w - 1
	}

	return base + bits.TrailingZeros64(w)
}

// size returns the length of the encoded index.
func (r *rankIndex) size() int {
	return 8*len(r.unary) + 4*len(r.samples) + len(r.tags)
}

func (r *rankIndex) append(b []byte) []byte {
	for _, w := range r.unary {
		b = binary.LittleEndian.AppendUint64(b, w)
	}
	for _, s := range r.samples {
		b = binary.LittleEndian.AppendUint32(b, s)
	}

	return append(b, r.tags...)
}

// decodeIndex reads an index of n coins and returns what follows it.
func decodeIndex(b []byte, n uint32) (rankIndex, []byte, error) {
	r := rankIndex{
		n:       n,
		unary:   make([]uint64, unaryWords(n)),
		samples: make([]uint32, sampleCount(n)),
		tags:    make([]uint8, n),
	}
	if len(b) < r.size() {
		return r, nil, ErrCorrupt
	}
	for i := range r.unary {
		r.unary[i] = binary.LittleEndian.Uint64(b)
		b = b[8:]
	}
	for i := range r.samples {
		r.samples[i] = binary.LittleEndian.Uint32(b)
		b = b[4:]
	}
	copy(r.tags, b)

	return r, b[n:], nil
}
