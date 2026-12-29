// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package coinbench measures how fast a store of unspent coins does what a node
// asks of it. The coins are made up, but their number, their size, and the age
// at which they are spent are those of mainnet.
package coinbench

import (
	"bytes"
	"encoding/binary"
	"iter"
	"math/rand/v2"
	"slices"
)

const (
	// numGroups is the number of ranges of keys that the sorted coins are
	// made in, one after the other.
	numGroups = 4096

	// The following are averages of the blocks of 2025 and 2026 in the
	// sample for BenchmarkMainnetBlocks. Coins that are created and spent in
	// the same block never get to a store and don't count.
	spendsPerBlock  = 5500
	createsPerBlock = 5700
	journalPerBlock = 220_000
)

// Row is a coin as btcd stores it: the key is the transaction ID and the output
// index, and the value the height, amount and script.
type Row struct{ Key, Value []byte }

// mix is the finalizer of splitmix64.
func mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
	x = (x ^ x>>27) * 0x94d049bb133111eb
	return x ^ x>>31
}

// CoinKey returns the key of the coin with a number. A quarter of the coins come
// from the same transaction as another one.
func CoinKey(id uint64) []byte {
	index := byte(0)
	for id >= numGroups && mix(id)%4 == 0 {
		id -= numGroups
		index++
	}
	index += byte(mix(id) >> 8 & 1)
	key := make([]byte, 33)
	for i := range uint64(4) {
		binary.BigEndian.PutUint64(key[8*i:], mix(id<<2|i))
	}

	// The group is the first 12 bits.
	group := id % numGroups
	key[0] = byte(group >> 4)
	key[1] = byte(group<<4) | key[1]&15
	key[32] = index

	return key
}

// valueSizes has the sizes of values in percent.
var valueSizes = []struct{ size, percent int }{
	{29, 34}, {28, 17}, {30, 17}, {27, 12}, {41, 7}, {40, 6}, {42, 3},
	{31, 2}, {26, 1}, {25, 1},
}

// CoinValue returns the value of the coin with a number. Like in a real one, all
// but a few bytes are part of a hash.
func CoinValue(id uint64) []byte {
	r := mix(^id)
	percent, size := int(r%100), 29
	for _, s := range valueSizes {
		if percent < s.percent {
			size = s.size
			break
		}
		percent -= s.percent
	}
	value := make([]byte, 48)
	for i := range uint64(6) {
		binary.BigEndian.PutUint64(value[8*i:], mix(r+i))
	}

	// The height starts in the same way for all recent coins, and scripts
	// start with their type.
	value[0] = 0xf0 | value[0]&3
	if size >= 39 {
		value[size-34], value[size-33] = 0x51, 0x20
	} else {
		value[size-21] = byte(r >> 32 & 1)
	}

	return value[:size]
}

// SortedCoins returns the coins with a number below n in the order of their
// keys.
func SortedCoins(n uint64) iter.Seq2[[]byte, []byte] {
	return func(yield func(key, value []byte) bool) {
		for group := range uint64(numGroups) {
			var rows []Row
			for id := group; id < n; id += numGroups {
				rows = append(rows, Row{CoinKey(id), CoinValue(id)})
			}
			slices.SortFunc(rows, func(a, b Row) int {
				return bytes.Compare(a.Key, b.Key)
			})
			for _, row := range rows {
				if !yield(row.Key, row.Value) {
					return
				}
			}
		}
	}
}

// Chain picks the coins that blocks spend and create.
type Chain struct {
	rng *rand.Rand

	// base is the number of coins from before the first block. They are
	// spent in a random order, of which numOld are done.
	base, numOld uint64

	// next is the number of the next coin.
	next uint64

	// recent has the unspent coins of each block.
	recent [][]uint64
}

// NewChain returns a chain whose first block comes after base coins, which have the
// numbers below base.
func NewChain(base uint64) *Chain {
	return &Chain{
		rng: rand.New(rand.NewPCG(1, 2)), base: base, next: base,
	}
}

// OldCoin returns the number of the coin from before the first block that is
// spent as the i-th.
func (c *Chain) OldCoin(i uint64) uint64 {
	// The factor is a prime, so this visits each coin once.
	const prime = 4_294_967_291
	return (i%c.base*(prime%c.base) + c.base/3) % c.base
}

// Block returns the coins that the next block spends and creates.
func (c *Chain) Block() (spent, created []uint64) {
	for range spendsPerBlock {
		// Of the coins that are spent, 60% are less than a day old, and
		// most of these much less. Another 15% are less than a week.
		age := len(c.recent)
		switch p, r := c.rng.Float64(), c.rng.Float64(); {
		case p < 0.6:
			age = int(144 * r * r * r)
		case p < 0.75:
			age = 144 + int(856*r)
		}
		if age < len(c.recent) {
			from := &c.recent[len(c.recent)-1-age]
			if n := len(*from); n > 0 {
				i := c.rng.IntN(n)
				spent = append(spent, (*from)[i])
				(*from)[i] = (*from)[n-1]
				*from = (*from)[:n-1]
				continue
			}
		}
		spent = append(spent, c.OldCoin(c.numOld))
		c.numOld++
	}
	for range createsPerBlock {
		created = append(created, c.next)
		c.next++
	}
	c.recent = append(c.recent, slices.Clone(created))

	return spent, created
}

// Journal returns the hash and spend journal of a block. The size of a journal
// varies as that of blocks does.
func Journal(height int) ([32]byte, []byte) {
	rng := rand.New(rand.NewPCG(3, uint64(height)))
	var hash [32]byte
	for i := range 4 {
		binary.LittleEndian.PutUint64(hash[8*i:], rng.Uint64())
	}
	data := make([]byte, journalPerBlock/2+rng.IntN(journalPerBlock))
	for i := 0; i+8 <= len(data); i += 8 {
		binary.LittleEndian.PutUint64(data[i:], rng.Uint64())
	}

	return hash, data
}
