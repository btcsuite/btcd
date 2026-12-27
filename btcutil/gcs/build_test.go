// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package gcs

import (
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/aead/siphash"
	"github.com/kkdai/bstream"
	"github.com/stretchr/testify/require"
)

// referenceFilter builds a filter in the plain way: a map for equal items, a sort,
// and one bit after the other.
func referenceFilter(p uint8, m uint64, key [KeySize]byte, data [][]byte,
	unique bool) []byte {

	if unique {
		seen := make(map[string]bool)
		data = slices.DeleteFunc(slices.Clone(data), func(d []byte) bool {
			old := seen[string(d)]
			seen[string(d)] = true

			return old
		})
	}
	modulus := uint64(len(data)) * m
	values := make([]uint64, len(data))
	for i, d := range data {
		values[i] = fastReduction(
			siphash.Sum64(d, &key), modulus>>32,
			uint64(uint32(modulus)),
		)
	}
	slices.Sort(values)

	b := bstream.NewBStreamWriter(0)
	last := uint64(0)
	for _, v := range values {
		delta := v - last
		last = v
		for range delta >> p {
			b.WriteBit(true)
		}
		b.WriteBit(false)
		b.WriteBits(delta&(1<<p-1), int(p))
	}

	return append(binary.BigEndian.AppendUint32(nil, uint32(len(data))),
		b.Bytes()...)
}

// serialized returns the number of items and the data of a filter.
func serialized(f *Filter) []byte {
	return append(binary.BigEndian.AppendUint32(nil, f.n), f.filterData...)
}

// TestBuildMatchesReference compares filters with those of referenceFilter, for
// sets of all sizes, with and without equal items.
func TestBuildMatchesReference(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(1, 2))
	random := func(length int) []byte {
		d := make([]byte, length)
		for i := range d {
			d[i] = byte(rng.Uint32())
		}

		return d
	}
	for round := range 3000 {
		n := round % 300
		if round%100 == 99 {
			n = rng.IntN(20_000)
		}

		// Few different items make long runs of equal ones.
		different := 1 + rng.IntN(n+1)
		pool := make([][]byte, different)
		for i := range pool {
			pool[i] = random(rng.IntN(70))
		}
		data := make([][]byte, n)
		for i := range data {
			data[i] = pool[rng.IntN(different)]
		}

		p, m := uint8(19), uint64(784931)
		if round%2 == 1 {
			// The quotients are up to about 100 times as long.
			p = uint8(1 + rng.IntN(32))
			m = 1 + rng.Uint64N(100<<p)
		}
		key := [KeySize]byte(random(KeySize))

		f, err := BuildGCSFilter(p, m, key, data)
		require.NoError(t, err)
		require.Equal(
			t, referenceFilter(p, m, key, data, false), serialized(f),
		)
		f, err = BuildUniqueGCSFilter(p, m, key, data)
		require.NoError(t, err)
		require.Equal(
			t, referenceFilter(p, m, key, data, true), serialized(f),
		)
	}
}

// TestDistinct checks that different items with the same hash all count. Nobody
// knows such items for SipHash, so the test makes up the hashes.
func TestDistinct(t *testing.T) {
	t.Parallel()

	data := [][]byte{{1}, {2}, {1}, {3}, {2}, {1}}
	items := make([]hashedItem, len(data))
	for i := range items {
		items[i] = hashedItem{hash: 7, item: uint32(i)}
	}
	kept := distinct(items, data)
	require.Equal(t, []hashedItem{{7, 0}, {7, 1}, {7, 3}}, kept)
}

// TestSortBucket covers buckets on both sides of maxInsertion.
func TestSortBucket(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 4))
	for n := range 3 * maxInsertion {
		items := make([]hashedItem, n)
		want := make([]uint64, n)
		for i := range items {
			want[i] = rng.Uint64N(20)
			items[i] = hashedItem{hash: want[i]}
		}
		sortBucket(items)
		slices.Sort(want)
		for i := range items {
			require.Equal(t, want[i], items[i].hash)
		}
	}
}
