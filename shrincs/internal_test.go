package shrincs

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"math/bits"
	"testing"

	"pgregory.net/rapid"
)

// ceilDiv mirrors the reference implementation's ceildiv.
func ceilDiv(a, b int) int {
	return (a + b - 1) / b
}

// TestDerivedConstants recomputes every derived constant with the formulas
// of the reference implementation, and pins the sizes the leaf-version BIP
// quotes.
func TestDerivedConstants(t *testing.T) {
	t.Parallel()

	count1 := ceilDiv(128, wotsTWChainBits)
	checksumMax := count1 * (1<<wotsTWChainBits - 1)
	count2 := ceilDiv(bits.Len(uint(checksumMax)), wotsTWChainBits)
	cCount := ceilDiv(128, wotsCChainBits)
	constantSum := ceilDiv(
		(cCount-1)*(1<<wotsCChainBits-1)+
			1<<wotsCChainBits-
			1<<(wotsCChainBits*cCount-128),
		2,
	)

	checks := []struct {
		name      string
		got, want int
	}{
		{"wotsTWChainCount1", wotsTWChainCount1, count1},
		{"wotsTWChecksumMax", wotsTWChecksumMax, checksumMax},
		{"wotsTWChainCount2", wotsTWChainCount2, count2},
		{"wotsCChainCount", wotsCChainCount, cCount},
		{"wotsCConstantSum", wotsCConstantSum, constantSum},
		{"forsDigestSize", forsDigestSize,
			ceilDiv(sphxFORSCount*sphxFORSHeight, 8)},
		{"sphxDigestPrefixSize", sphxDigestPrefixSize, 24},
		{"StatefulSignatureSizeMin", StatefulSignatureSizeMin, 548},
		{"StatefulSignatureSizeMax", StatefulSignatureSizeMax, 4615},
		{"StatelessSignatureSize", StatelessSignatureSize, 5777},
		{"PrivateKeySize", PrivateKeySize, 82},
		{"PublicKeySize", PublicKeySize, 48},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestAddressSerialization ports verify_address_serialization from the
// reference test suite.
func TestAddressSerialization(t *testing.T) {
	t.Parallel()

	const (
		height  = 7
		index   = 0x0102030405060708
		keypair = 0x11121314
		chain   = 0x21222324
		step    = 0x31323334
		depth   = 0x92
	)

	word := func(v uint32) []byte {
		return binary.BigEndian.AppendUint32(nil, v)
	}
	cat := func(parts ...[]byte) []byte {
		return bytes.Join(parts, nil)
	}
	zero := word(0)

	cases := []struct {
		name    string
		adrs    address
		typ     byte
		payload []byte
	}{
		{"WotsTwHash", wotsTWHashAddr(height, index, keypair, chain, step),
			slWOTSTWHash, cat(word(keypair), word(chain), word(step))},
		{"WotsTwPrf", wotsTWPRFAddr(height, index, keypair, chain),
			slWOTSTWPRF, cat(word(keypair), word(chain), zero)},
		{"WotsTwPk", wotsTWPKAddr(height, index, keypair),
			slWOTSTWPK, cat(word(keypair), zero, zero)},
		{"XmssTree", xmssTreeAddr(height, index, chain, step),
			slXMSSTree, cat(zero, word(chain), word(step))},
		{"ForsTree", forsTreeAddr(height, index, keypair, chain, step),
			slFORSTree, cat(word(keypair), word(chain), word(step))},
		{"ForsRoots", forsRootsAddr(height, index, keypair),
			slFORSRoots, cat(word(keypair), zero, zero)},
		{"ForsPrf", forsPRFAddr(height, index, keypair, step),
			slFORSPRF, cat(word(keypair), zero, word(step))},
		{"WotsCHash", wotsCHashAddr(height, index, chain, step),
			sfWOTSCHash, cat(zero, word(chain), word(step))},
		{"WotsCPrf balanced",
			wotsCPRFAddr(
				height, index,
				Structure{ShapeBalanced, depth}, chain,
			),
			sfWOTSCPRF,
			cat([]byte{1, depth, 0, 0}, word(chain), zero)},
		{"WotsCPrf unbalanced",
			wotsCPRFAddr(
				height, index,
				Structure{ShapeUnbalanced, depth}, chain,
			),
			sfWOTSCPRF,
			cat([]byte{0, depth, 0, 0}, word(chain), zero)},
		{"WotsCPk", wotsCPKAddr(height, index),
			sfWOTSCPK, cat(zero, zero, zero)},
		{"WotsCGrind", wotsCGrindAddr(height, index),
			sfWOTSCGrind, cat(zero, zero, zero)},
		{"FxmssTree", fxmssTreeAddr(height, index),
			sfFXMSSTree, cat(zero, zero, zero)},
	}
	for _, c := range cases {
		want := cat(
			[]byte{height},
			binary.BigEndian.AppendUint64(nil, index),
			[]byte{c.typ},
			c.payload,
		)
		if !bytes.Equal(c.adrs[:], want) {
			t.Errorf("%s: got %x, want %x", c.name, c.adrs[:], want)
		}
	}
}

// base2bReference decomposes x with big-integer arithmetic: it reads x as a
// big-endian integer padded with zero bits to outLen*b bits and slices off b
// bits at a time from the top.
func base2bReference(x []byte, b, outLen int) []uint32 {
	totalBits := outLen * b
	padded := make([]byte, ceilDiv(totalBits, 8))
	copy(padded, x)

	v := new(big.Int).SetBytes(padded)
	v.Rsh(v, uint(len(padded)*8-totalBits))

	mask := big.NewInt(1<<b - 1)
	out := make([]uint32, outLen)
	for i := outLen - 1; i >= 0; i-- {
		out[i] = uint32(new(big.Int).And(v, mask).Uint64())
		v.Rsh(v, uint(b))
	}

	return out
}

// TestBase2bMatchesBigInt checks base2b, including its zero-padding of a
// short input, against an independent big-integer decomposition.
func TestBase2bMatchesBigInt(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		x := rapid.SliceOfN(rapid.Byte(), 0, 40).Draw(t, "x")
		b := rapid.IntRange(1, 24).Draw(t, "b")
		outLen := rapid.IntRange(0, 40).Draw(t, "outLen")

		got := make([]uint32, outLen)
		base2b(x, b, got)

		want := base2bReference(x, b, outLen)
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("digit %d: got %d, want %d", i, got[i],
					want[i])
			}
		}
	})
}

// TestWOTSTWIndexesMatchFIPS checks the checksum digits against the FIPS 205
// construction the reference gives as wots_tw_message_to_indexes_alt, and
// that the message and checksum digits always sum to the checksum maximum
// plus the checksum.
func TestWOTSTWIndexesMatchFIPS(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		var msg node
		copy(msg[:], rapid.SliceOfN(rapid.Byte(), n, n).Draw(t, "msg"))

		got := wotsTWIndexes(&msg)

		var msgDigits [wotsTWChainCount1]uint32
		base2b(msg[:], wotsTWChainBits, msgDigits[:])

		var sum uint32
		for i, d := range msgDigits {
			if got[i] != d {
				t.Fatalf("message digit %d: got %d, want %d",
					i, got[i], d)
			}
			sum += d
		}

		// FIPS 205 shifts the checksum left so its digits end on a
		// byte boundary, then decomposes the bytes.
		shift := (8 - (wotsTWChainBits*wotsTWChainCount2)%8) % 8
		checksum := (wotsTWChecksumMax - sum) << shift
		csBytes := []byte{byte(checksum >> 8), byte(checksum)}

		var csDigits [wotsTWChainCount2]uint32
		base2b(csBytes, wotsTWChainBits, csDigits[:])
		for i, d := range csDigits {
			if got[wotsTWChainCount1+i] != d {
				t.Fatalf("checksum digit %d: got %d, want %d",
					i, got[wotsTWChainCount1+i], d)
			}
		}
	})
}

// isFXMSSLeaf reports whether (index, height) is a leaf of a tree with
// structure s, using the rule fxmssNode applies.
func isFXMSSLeaf(s Structure, index uint64, height uint8) bool {
	depth := FXMSSHeight - height
	if depth > s.Depth {
		return false
	}
	if depth == s.Depth {
		return true
	}

	// Above the bottom layer, only an unbalanced tree has leaves, and
	// they are the right children of the left spine.
	return s.Shape == ShapeUnbalanced && index == 1
}

// TestLeafSelect checks that every usable counter selects a distinct leaf
// of the tree, and that every counter past the last selects none.
func TestLeafSelect(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		s := Structure{
			Shape: Shape(rapid.IntRange(0, 1).Draw(t, "shape")),
			Depth: uint8(rapid.IntRange(0, 10).Draw(t, "depth")),
		}

		last, ok := mustTree(s).MaxStateCounter()
		if s.Depth == 0 {
			if ok {
				t.Fatalf("depth 0 reports a usable counter")
			}
			if _, sel := mustTree(s).Leaf(0); sel {
				t.Fatalf("depth 0 selected a leaf")
			}
			return
		}

		seen := make(map[[2]uint64]bool)
		for ctr := uint64(0); ctr <= last; ctr++ {
			leaf, sel := mustTree(s).Leaf(ctr)
			if !sel {
				t.Fatalf("counter %d selects no leaf", ctr)
			}
			index, height := leaf.index, FXMSSHeight-leaf.depth
			if !isFXMSSLeaf(s, index, height) {
				t.Fatalf("counter %d selects non-leaf (%d, %d)",
					ctr, index, height)
			}

			pos := [2]uint64{index, uint64(height)}
			if seen[pos] {
				t.Fatalf("counter %d reuses leaf %v", ctr, pos)
			}
			seen[pos] = true
		}

		beyond := rapid.Uint64Min(last+1).Draw(t, "beyond")
		if _, sel := mustTree(s).Leaf(beyond); sel {
			t.Fatalf("counter %d past %d selected a leaf", beyond, last)
		}
	})
}

// TestLeafSelectWideTrees covers the counter range of the deepest trees,
// where the last balanced leaf has the largest 32-bit index.
func TestLeafSelectWideTrees(t *testing.T) {
	t.Parallel()

	b32 := mustTree(Structure{Shape: ShapeBalanced, Depth: BXMSSMaxDepth})
	last, ok := b32.MaxStateCounter()
	if !ok || last != 1<<32-1 {
		t.Fatalf("BXMSS depth 32 last counter = %d, %v", last, ok)
	}
	leaf, sel := b32.Leaf(1<<32 - 1)
	if !sel || leaf.index != 1<<32-1 || leaf.depth != BXMSSMaxDepth {
		t.Fatalf("BXMSS depth 32 max counter: (%+v, %v)", leaf, sel)
	}

	if _, sel := b32.Leaf(1 << 32); sel {
		t.Fatal("BXMSS depth 32 accepted counter 2**32")
	}

	// A joined tree can use counters wider than its leaf indexes.
	// The left subtree keeps all 32 bits and the right leaf starts
	// at the first counter beyond the balanced tree.
	joined, err := Join(b32, Tree{})
	if err != nil {
		t.Fatal(err)
	}
	last, ok = joined.MaxStateCounter()
	if !ok || last != 1<<32 {
		t.Fatalf("joined last counter = %d, %v", last, ok)
	}
	leaf, sel = joined.Leaf(last - 1)
	if !sel || leaf.depth != 33 || leaf.index != 1<<32-1 {
		t.Fatalf("joined last left leaf: (%+v, %v)", leaf, sel)
	}
	leaf, sel = joined.Leaf(last)
	if !sel || leaf.depth != 1 || leaf.index != 1 {
		t.Fatalf("joined right leaf: (%+v, %v)", leaf, sel)
	}

	b31 := mustTree(Structure{Shape: ShapeBalanced, Depth: 31})
	if _, sel := b31.Leaf(1 << 31); sel {
		t.Fatalf("BXMSS depth 31 accepted counter 2**31")
	}

	u255 := Unbalanced(FXMSSHeight)
	leaf, sel = u255.Leaf(FXMSSHeight)
	if !sel || leaf.index != 0 || leaf.depth != FXMSSHeight {
		t.Fatalf("UXMSS depth 255 last leaf: (%+v, %v)", leaf, sel)
	}
	if _, sel := u255.Leaf(FXMSSHeight + 1); sel {
		t.Fatalf("UXMSS depth 255 accepted counter 256")
	}
}

// mustTree returns the layout of a prescribed structure, which must be
// valid.
func mustTree(s Structure) Tree {
	t, err := s.Tree()
	if err != nil {
		panic(err)
	}

	return t
}
