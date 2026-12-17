package shrincs

import (
	"bytes"
	"encoding/binary"
	"testing"

	"pgregory.net/rapid"
)

// TestCompressMatchesDefinition checks every lane count of compress against
// crypto/sha256 on the whole input, for random addresses and for messages of
// one and two nodes, mixed within a call.
func TestCompressMatchesDefinition(t *testing.T) {
	eachCompress(t, func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			pkSeed := drawNode(t, "pkSeed")
			h := newHasher(&pkSeed)

			var prefix address
			copy(prefix[:], rapid.SliceOfN(
				rapid.Byte(), addressSize, addressSize,
			).Draw(t, "prefix"))
			h.lanes.setPrefix(&prefix)

			for count := 1; count <= laneCount; count++ {
				var want [laneCount]node
				for i := range count {
					word2 := rapid.Uint16().Draw(t, "word2")
					word3 := rapid.Uint32().Draw(t, "word3")
					left := drawNode(t, "left")
					m := bytes.Clone(left[:])

					var right *node
					if rapid.Bool().Draw(t, "pair") {
						r := drawNode(t, "right")
						right = &r
						m = append(m, r[:]...)
					}
					h.lanes.set(i, word2, word3, &left, right)

					adrs := prefix
					binary.BigEndian.PutUint16(
						adrs[16:], word2,
					)
					binary.BigEndian.PutUint32(
						adrs[18:], word3,
					)
					want[i] = tweakDefinition(
						&pkSeed, adrs[:], m,
					)
				}

				h.compress(count)
				for i := range count {
					if got := h.lanes.out[i]; got != want[i] {
						t.Fatalf("lane %d of %d: got "+
							"%x, want %x", i, count,
							got, want[i])
					}
				}
			}
		})
	})
}

// TestCompressRandomBlocks checks compress on blocks of random bytes, which
// covers message words that the padding holds constant in every real input.
// No input of SHA-256 ends in such a block, so the expected value is the
// chaining value of the standard library after the block.
func TestCompressRandomBlocks(t *testing.T) {
	eachCompress(t, func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			pkSeed := drawNode(t, "pkSeed")
			h := newHasher(&pkSeed)

			l := &h.lanes
			raw := rapid.SliceOfN(
				rapid.Byte(), laneHeadSize+laneCount*laneTailSize,
				laneHeadSize+laneCount*laneTailSize,
			).Draw(t, "blocks")
			copy(l.head[:], raw)
			for i := range l.tail {
				copy(l.tail[i][:], raw[laneHeadSize+i*laneTailSize:])
			}

			for count := 1; count <= laneCount; count++ {
				l.out = [laneCount]node{}
				h.compress(count)

				for i := range count {
					err := h.restore.UnmarshalBinary(
						h.midstate[:],
					)
					if err != nil {
						t.Fatal(err)
					}
					h.w.Write(l.head[:])
					h.w.Write(l.tail[i][:])
					state, err := h.save.AppendBinary(nil)
					if err != nil {
						t.Fatal(err)
					}

					want := node(state[len(sha256Magic):][:n])
					if l.out[i] != want {
						t.Fatalf("lane %d of %d: got "+
							"%x, want %x", i, count,
							l.out[i], want)
					}
				}
			}
		})
	})
}
