package shrincs

import (
	"bytes"
	"testing"
)

// FuzzParseTree checks that ParseTree never panics, and that a tree it
// accepts serializes back to the input it was parsed from and selects a leaf
// for exactly the counters up to its last one.
func FuzzParseTree(f *testing.F) {
	f.Add([]byte{0, 255})
	f.Add([]byte{1, 32})
	f.Add([]byte{1, 33})
	f.Add([]byte{1, 64})
	f.Add([]byte{2, 1, 3, 0, 4})
	f.Add([]byte{2, 2, 0, 1, 1, 2, 1, 0, 0, 7})

	f.Fuzz(func(t *testing.T, b []byte) {
		tr, err := ParseTree(b)
		if err != nil {
			return
		}
		if !bytes.Equal(tr.Serialize(), b) {
			t.Fatalf("tree %x serializes to %x", b, tr.Serialize())
		}

		last, ok := tr.MaxStateCounter()
		if !ok {
			if tr.Depth() != 0 {
				t.Fatalf("tree of depth %d has no leaf", tr.Depth())
			}
			return
		}
		for _, ctr := range []uint64{0, last / 2, last} {
			leaf, ok := tr.Leaf(ctr)
			if !ok || leaf.Depth() == 0 || leaf.Depth() > tr.Depth() {
				t.Fatalf("counter %d: leaf %+v, ok %v", ctr, leaf,
					ok)
			}
		}
		if last < ^uint64(0) {
			if _, ok := tr.Leaf(last + 1); ok {
				t.Fatalf("counter past the last selects a leaf")
			}
		}
	})
}

// FuzzParsePrivateKey checks that ParsePrivateKey never panics, and that a
// key it accepts serializes back to its input and has a public key that
// ParsePublicKey reads back unchanged.
func FuzzParsePrivateKey(f *testing.F) {
	for _, tr := range []Tree{Unbalanced(3), mustBalanced(f, 2)} {
		sk, err := GenerateKey(bytes.Repeat([]byte{7}, SeedSize), tr)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(sk.Serialize())
	}
	joined, err := Join(Unbalanced(1), mustBalanced(f, 1))
	if err != nil {
		f.Fatal(err)
	}
	sk, err := GenerateKey(bytes.Repeat([]byte{9}, SeedSize), joined)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(sk.Serialize())
	f.Add(make([]byte, PrivateKeySize))

	f.Fuzz(func(t *testing.T, b []byte) {
		sk, err := ParsePrivateKey(b)
		if err != nil {
			return
		}
		if !bytes.Equal(sk.Serialize(), b) {
			t.Fatalf("key does not serialize back to its input")
		}

		pkBytes := sk.PubKey().Serialize()
		pk, err := ParsePublicKey(pkBytes)
		if err != nil {
			t.Fatalf("ParsePublicKey: %v", err)
		}
		if !bytes.Equal(pk.Serialize(), pkBytes) {
			t.Fatalf("public key does not round-trip")
		}
		if pk.Mode() != sk.Mode() {
			t.Fatalf("modes %v and %v", pk.Mode(), sk.Mode())
		}
	})
}

// fuzzMaxLeaves bounds the layouts FuzzSignVerify generates keys for, since
// key generation and uncached signing cost time in the number of leaves.
const fuzzMaxLeaves = 64

// FuzzSignVerify generates a key from a fuzzed seed and layout, signs a
// fuzzed message under a fuzzed context and counter, and checks that the
// signature verifies, and that flipping any one of its bits, chosen by the
// fuzzer, makes it fail. A counter past the last leaf exercises the
// stateless fallback.
func FuzzSignVerify(f *testing.F) {
	f.Add([]byte("seed"), []byte{0, 3}, []byte("msg"), []byte("ctx"),
		uint64(1), uint16(0))
	f.Add([]byte{1}, []byte{1, 2}, []byte{}, []byte{}, uint64(3),
		uint16(4000))
	f.Add([]byte{2}, []byte{2, 0, 1, 1, 1}, []byte{0xff}, []byte{},
		uint64(2), uint16(77))

	f.Fuzz(func(t *testing.T, seedSrc, treeBytes, msg, ctx []byte,
		ctr uint64, flip uint16) {

		tr, err := ParseTree(treeBytes)
		if err != nil {
			return
		}
		last, ok := tr.MaxStateCounter()
		if !ok || last >= fuzzMaxLeaves {
			return
		}
		if len(ctx) > MaxContextSize {
			ctx = ctx[:MaxContextSize]
		}

		seed := make([]byte, SeedSize)
		for i := range seed {
			if len(seedSrc) > 0 {
				seed[i] = seedSrc[i%len(seedSrc)] + byte(i)
			}
		}
		sk, err := GenerateKey(seed, tr)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}

		// Stateless signatures cost milliseconds, so only about one
		// counter in nine lands past the last leaf and falls back to
		// them, and a layout with fewer than eight leaves never does.
		ctr %= (last + 1) * 9 / 8
		sig, err := sk.Sign(msg, ctx, WithStateCounter(ctr))
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		pk := sk.PubKey()
		if !Verify(msg, sig, ctx, pk) {
			t.Fatalf("signature does not verify")
		}

		bit := int(flip) % (8 * len(sig))
		sig[bit/8] ^= 1 << (bit % 8)
		if Verify(msg, sig, ctx, pk) {
			t.Fatalf("signature verified with bit %d flipped", bit)
		}
	})
}

// mustBalanced returns Balanced(depth) or fails.
func mustBalanced(tb testing.TB, depth uint8) Tree {
	tb.Helper()

	tr, err := Balanced(depth)
	if err != nil {
		tb.Fatal(err)
	}

	return tr
}
