// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"encoding/binary"
	"math/bits"
)

// bitWriter appends numbers of any width to a byte slice, lowest bit first.
type bitWriter struct {
	b    []byte
	acc  uint64
	have uint
}

// write appends the low bits of v. The others must be zero, and n at most 56.
func (w *bitWriter) write(v uint64, n uint) {
	w.acc |= v << w.have
	w.have += n
	for w.have >= 8 {
		w.b = append(w.b, byte(w.acc))
		w.acc >>= 8
		w.have -= 8
	}
}

// writeWide appends up to 64 bits.
func (w *bitWriter) writeWide(v uint64, n uint) {
	if n > 32 {
		w.write(v&(1<<32-1), 32)
		v >>= 32
		n -= 32
	}
	w.write(v, n)
}

// align fills the last byte with zeros.
func (w *bitWriter) align() {
	if w.have > 0 {
		w.b = append(w.b, byte(w.acc))
		w.acc, w.have = 0, 0
	}
}

// bitReader reads what a bitWriter has written. Beyond the end it returns zeros
// and sets over.
type bitReader struct {
	b    []byte
	pos  uint
	over bool
}

// read returns the next n bits, which are at most 56.
func (r *bitReader) read(n uint) uint64 {
	v := peek(r.b, r.pos) & (1<<n - 1)
	r.pos += n
	if r.pos > uint(len(r.b))*8 {
		r.over = true
	}

	return v
}

func (r *bitReader) readWide(n uint) uint64 {
	if n <= 32 {
		return r.read(n)
	}
	low := r.read(32)

	return low | r.read(n-32)<<32
}

// peek returns at least 57 bits from a position on.
func peek(b []byte, pos uint) uint64 {
	at := pos / 8
	if at+8 <= uint(len(b)) {
		return binary.LittleEndian.Uint64(b[at:]) >> (pos % 8)
	}
	var tail [8]byte
	if at < uint(len(b)) {
		copy(tail[:], b[at:])
	}

	return binary.LittleEndian.Uint64(tail[:]) >> (pos % 8)
}

// writeCount appends a number from one on in Elias' gamma code, which takes one
// bit for a one and three for a two or three.
func (w *bitWriter) writeCount(v uint32) {
	n := uint(bits.Len32(v)) - 1
	w.write(1<<n, n+1)
	w.write(uint64(v)&(1<<n-1), n)
}

func (r *bitReader) readCount() uint32 {
	n := uint(bits.TrailingZeros64(peek(r.b, r.pos)))
	if n > 31 {
		r.over = true
		return 1
	}
	r.pos += n + 1

	return 1<<n | uint32(r.read(n))
}

// writeGap appends the distance between two positions, which is at least one:
// first its length, then what follows its leading bit. Distances spread over all
// orders of magnitude, and this takes about the same for each.
func (w *bitWriter) writeGap(v uint32) {
	n := uint(bits.Len32(v)) - 1
	w.write(uint64(n)|(uint64(v)&(1<<n-1))<<5, n+5)
}

func (r *bitReader) readGap() uint32 {
	v := peek(r.b, r.pos)
	n := uint(v & 31)
	r.pos += n + 5
	if r.pos > uint(len(r.b))*8 {
		r.over = true
	}

	return 1<<n | uint32(v>>5&(1<<n-1))
}
