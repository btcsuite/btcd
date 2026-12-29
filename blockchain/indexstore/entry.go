// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"cmp"
	"encoding/binary"

	"github.com/aead/siphash"
	"github.com/btcsuite/btcd/chainhash/v2"
)

const (
	// txHashBits is how much of a transaction ID's hash is stored. A run of
	// 1.5 billion transactions implies 31 of them by the place of an entry,
	// so that 9 are left to tell entries apart. More bits would save a
	// lookup from reading the wrong transactions now and then.
	txHashBits = 40

	// groupBits is the binary logarithm of the number of transactions in a
	// group.
	groupBits = 4
	groupSize = 1 << groupBits
)

// Salt is the secret that hashes depend on, so that nobody can make many
// transactions or addresses with similar ones.
type Salt [16]byte

// txEntry says that a transaction is in a group.
type txEntry struct {
	hash  uint64 // The top txHashBits are used, and the others zero.
	group uint32
}

func (e *txEntry) key() uint64 { return e.hash }

func (s *Salt) txHash(id *chainhash.Hash) uint64 {
	const low = 64 - txHashBits

	return siphash.Sum64(id[:], (*[16]byte)(s)) >> low << low
}

func compareTx(a, b txEntry) int {
	if a.hash != b.hash {
		return cmp.Compare(a.hash, b.hash)
	}

	return cmp.Compare(a.group, b.group)
}

// AddrHash is what is stored of a script or an address. See Salt.AddrHash. The high
// part comes first in the order.
//
// Nothing else is stored that could tell two with the same hash apart. Among 1.5
// billion of them, there is such a pair with a probability of about one in a
// million.
type AddrHash struct {
	high uint64
	low  uint16
}

// AddrHash returns the hash under which transactions are listed. The name can be
// any bytes that stand for what they have in common, like the hash of a script.
func (s *Salt) AddrHash(name []byte) AddrHash {
	sum := siphash.Sum128(name, (*[16]byte)(s))

	return AddrHash{
		binary.LittleEndian.Uint64(sum[:]),
		binary.LittleEndian.Uint16(sum[8:]),
	}
}

// posting says that a transaction involves an address. Slots number transactions
// in the order of the chain, but the first one of a block is a multiple of
// groupSize. So a slot is a group and the place in it.
type posting struct {
	AddrHash
	slot uint32
}

func (p *posting) key() uint64 { return p.high }

func comparePosting(a, b posting) int {
	if a.high != b.high {
		return cmp.Compare(a.high, b.high)
	}
	if a.low != b.low {
		return cmp.Compare(a.low, b.low)
	}

	return cmp.Compare(a.slot, b.slot)
}

// mergeSorted merges the sorted pieces of a slice that end at the given places.
// It returns either the slice or the other one, which must be as long.
func mergeSorted[T any](s, tmp []T, ends []int, compare func(a, b T) int) []T {
	for len(ends) > 1 {
		start, n := 0, 0
		for i := 0; i < len(ends); i += 2 {
			mid := ends[i]
			end := mid
			if i+1 < len(ends) {
				end = ends[i+1]
			}
			merge2(tmp[start:end], s[start:mid], s[mid:end], compare)
			start = end
			ends[n] = end
			n++
		}
		ends = ends[:n]
		s, tmp = tmp, s
	}

	return s
}

func merge2[T any](to, a, b []T, compare func(a, b T) int) {
	for len(a) > 0 && len(b) > 0 {
		if compare(b[0], a[0]) < 0 {
			to[0], b = b[0], b[1:]
		} else {
			to[0], a = a[0], a[1:]
		}
		to = to[1:]
	}
	copy(to[copy(to, a):], b)
}
