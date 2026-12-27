// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import "math/bits"

// bitmap has a bit for every coin of a run, which is set once the coin is spent.
// A bitmap that a base refers to is never changed.
type bitmap []uint64

func newBitmap(n uint32) bitmap { return make(bitmap, (uint64(n)+63)/64) }

func (b bitmap) has(pos uint32) bool { return b[pos/64]>>(pos%64)&1 != 0 }
func (b bitmap) set(pos uint32)      { b[pos/64] |= 1 << (pos % 64) }

func (b bitmap) count() uint32 {
	n := 0
	for _, w := range b {
		n += bits.OnesCount64(w)
	}

	return uint32(n)
}

// carry finds the coins of a merge's inputs that were spent while the merge was
// under way, and returns their positions in its output. Origin names the input
// that each coin of the output came from. The merge kept the order of every
// input and left out the coins of before, so the output's k-th coin from an input
// is the k-th one that wasn't in before. No coin has to be read again.
func carry(origin []uint8, before, now []bitmap) []uint32 {
	// late has the ranks, among the coins that the merge took from an
	// input, of those that were spent since.
	late := make([][]uint32, len(before))
	left := 0
	for i := range before {
		rank := uint32(0)
		for w := range before[i] {
			for d := now[i][w] &^ before[i][w]; d != 0; d &= d - 1 {
				bit := uint(bits.TrailingZeros64(d))
				below := ^before[i][w] & (1<<bit - 1)
				late[i] = append(late[i],
					rank+uint32(bits.OnesCount64(below)))
				left++
			}
			rank += uint32(bits.OnesCount64(^before[i][w]))
		}
	}

	out := make([]uint32, 0, left)
	seen := make([]uint32, len(before))
	for pos := 0; pos < len(origin) && left > 0; pos++ {
		i := origin[pos]
		if len(late[i]) > 0 && late[i][0] == seen[i] {
			out = append(out, uint32(pos))
			late[i] = late[i][1:]
			left--
		}
		seen[i]++
	}

	return out
}
