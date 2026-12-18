package shrincs

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// TestVerifyRejectsCounterWithoutConstantSum builds a stateful signature with
// the real secret key under a grinding counter whose index set does not have
// the constant sum. Every chain value and the authentication path are
// consistent with that counter, so the constant-sum rule is the only thing
// that can reject it. Without the rule, one honest signature is enough to
// forge on any digest whose index set dominates the signed one.
func TestVerifyRejectsCounterWithoutConstantSum(t *testing.T) {
	t.Parallel()

	sk, err := GenerateKey(bytes.Repeat([]byte{0x42}, SeedSize), Unbalanced(3))
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	const ctr = 1
	msg, ctx := []byte("msg"), []byte("ctx")
	good, err := sk.Sign(msg, ctx, WithStateCounter(ctr))
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if !Verify(msg, good, ctx, sk.PubKey()) {
		t.Fatalf("honest signature does not verify")
	}

	leaf, ok := sk.tree.Leaf(ctr)
	if !ok {
		t.Fatalf("counter selects no leaf")
	}
	height, index := FXMSSHeight-leaf.Depth(), leaf.Index()
	counterAt := 1 + n + leafIndexSize(leaf.Depth())

	r := node(good[1 : 1+n])
	m := [][]byte{contextPrefix(ctx), ctx, sk.pub.slRoot[:], msg}
	digest := hMsgSF(&r, &sk.pub.pkSeed, &sk.pub.sfRoot, height, index, m)

	// Take the first counter that fails the sum.
	h := newHasher(&sk.pub.pkSeed)
	var (
		bad   uint16
		idx   [wotsCChainCount]uint32
		found bool
	)
	for c := range 1 << 16 {
		got, ok := h.wotsCMapDigest(&digest, height, index, uint16(c))
		if !ok {
			bad, idx, found = uint16(c), got, true
			break
		}
	}
	if !found {
		t.Fatalf("every counter has the constant sum")
	}

	// Re-sign the chains for that counter's index set.
	forged := bytes.Clone(good)
	binary.BigEndian.PutUint16(forged[counterAt:], bad)

	var x [wotsCChainsSize]byte
	prfAdrs := wotsCPRFAddr(height, index, sk.leaf.structure, 0)
	h.chainSecrets(&prfAdrs, &sk.leaf.seed, x[:])
	adrs := wotsCHashAddr(height, index, 0, 0)
	h.chains(&adrs, x[:], chainStarts[:wotsCChainCount], idx[:])
	copy(forged[counterAt+2:], x[:])

	tips := x
	h.chains(&adrs, tips[:], idx[:], chainEnds[:wotsCChainCount])

	// The chains complete to the leaf's real public key, so the signature
	// is consistent in every respect but the sum.
	want := h.wotsCPubKey(&sk.leaf, height, index)
	if got := h.wotsCCompress(tips[:], height, index); got != want {
		t.Fatalf("forged chains do not reach the leaf public key")
	}

	if Verify(msg, forged, ctx, sk.PubKey()) {
		t.Fatalf("signature with a non-constant-sum counter verified")
	}
}

// TestHasherIgnoresEarlierCalls checks that no tweakable hash depends on what
// an earlier call left behind in the hasher's reused buffer.
func TestHasherIgnoresEarlierCalls(t *testing.T) {
	t.Parallel()

	seed := node{1, 2, 3}
	x, y := node{4}, node{5}
	digest := [32]byte{6}
	adrs := wotsCGrindAddr(200, 0x0102030405060708)

	// A hasher whose whole buffer was last filled by the largest input.
	dirty := func() *hasher {
		h := newHasher(&seed)
		a := wotsTWPKAddr(1, 2, 3)
		h.tweak(&a, bytes.Repeat([]byte{0xff}, wotsTWChainsSize))

		return h
	}
	calls := map[string]func(h *hasher) []byte{
		"f": func(h *hasher) []byte {
			r := h.f(&adrs, &x)
			return r[:]
		},
		"h2": func(h *hasher) []byte {
			r := h.h2(&adrs, &x, &y)
			return r[:]
		},
		"prf": func(h *hasher) []byte {
			r := h.prf(&adrs, &x)
			return r[:]
		},
		"hGrind": func(h *hasher) []byte {
			r := h.hGrind(&adrs, &digest, 7)
			return r[:]
		},
		// Five chains of different lengths fill every lane and leave
		// one lane to take a second chain.
		"chains": func(h *hasher) []byte {
			xs := bytes.Repeat(x[:], 5)
			a := wotsCHashAddr(200, 9, 0, 0)
			h.chains(
				&a, xs, []uint32{0, 3, 1, 0, 2},
				[]uint32{9, 15, 4, 1, 2},
			)
			return xs
		},
	}
	for name, call := range calls {
		if !bytes.Equal(call(dirty()), call(newHasher(&seed))) {
			t.Fatalf("%s depends on an earlier call", name)
		}
	}
}

// FuzzVerifyShaped stretches the fuzz input to the exact signature length its
// indicator byte calls for (give or take delta), and optionally grinds the
// WOTS+C counter, so that inputs get past the length and constant-sum checks
// and reach the chain and authentication-path code at every depth. FuzzVerify
// alone rarely leaves the seed shapes, since the length check depends on the
// indicator byte.
func FuzzVerifyShaped(f *testing.F) {
	f.Add(byte(254), int8(0), true, []byte("pk"), []byte("body"),
		[]byte("m"), []byte("c"))
	f.Add(byte(0), int8(0), true, []byte("pk"), []byte("body"),
		[]byte("m"), []byte{})
	f.Add(byte(191), int8(0), true, []byte{1}, []byte{0xff}, []byte{},
		[]byte{})
	f.Add(byte(255), int8(0), false, []byte{2}, []byte{3}, []byte{},
		[]byte{})
	f.Add(byte(200), int8(1), false, []byte{2}, []byte{3}, []byte{},
		[]byte{})

	// stretch repeats src to size bytes, varying each repetition.
	stretch := func(src []byte, size int) []byte {
		out := make([]byte, size)
		if len(src) == 0 {
			return out
		}
		for i := range out {
			out[i] = src[i%len(src)] + byte(i/len(src))
		}

		return out
	}

	f.Fuzz(func(t *testing.T, indicator byte, delta int8, grind bool,
		pkSrc, body, msg, ctx []byte) {

		pk, err := ParsePublicKey(stretch(pkSrc, PublicKeySize))
		if err != nil {
			t.Fatal(err)
		}
		if len(ctx) > MaxContextSize {
			ctx = ctx[:MaxContextSize]
		}

		size := StatelessSignatureSize
		depth := FXMSSHeight - indicator
		idxSize := leafIndexSize(depth)
		if indicator != FXMSSHeight {
			size = 1 + n + idxSize + 2 + wotsCChainsSize +
				int(depth)*n
		}
		size += int(delta) % 3
		sig := stretch(body, size)
		sig[0] = indicator

		exact := int(delta)%3 == 0
		if grind && exact && indicator != FXMSSHeight {
			at := 1 + n

			// Bring the index into range for its depth.
			var idxBytes [8]byte
			copy(idxBytes[8-idxSize:], sig[at:at+idxSize])
			index := binary.BigEndian.Uint64(idxBytes[:])
			if depth < fxmssIndexBits {
				index &= 1<<depth - 1
				binary.BigEndian.PutUint64(idxBytes[:], index)
				copy(sig[at:at+idxSize], idxBytes[8-idxSize:])
			}

			// Grind a counter that has the constant sum.
			r := node(sig[1:at])
			m := [][]byte{
				contextPrefix(ctx), ctx, pk.slRoot[:], msg,
			}
			digest := hMsgSF(
				&r, &pk.pkSeed, &pk.sfRoot, indicator, index, m,
			)
			h := newHasher(&pk.pkSeed)
			for c := range 1 << 16 {
				_, ok := h.wotsCMapDigest(
					&digest, indicator, index, uint16(c),
				)
				if ok {
					binary.BigEndian.PutUint16(
						sig[at+idxSize:], uint16(c),
					)
					break
				}
			}
		}

		if Verify(msg, sig, ctx, pk) {
			t.Fatalf("crafted signature verified")
		}
	})
}

// craftedStatefulKey returns a public key whose sf_root is the given node,
// with the pk_seed and sl_root of a fixed key, and that key's leaf secret.
// The tests below fold sf_root over a position or a value that no honest
// key would, to reach a verifier check that an honest root makes redundant.
func craftedStatefulKey(t *testing.T) (*PrivateKey, *hasher) {
	t.Helper()

	sk, err := GenerateKey(bytes.Repeat([]byte{0x5a}, SeedSize), Unbalanced(1))
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	return sk, newHasher(&sk.pub.pkSeed)
}

// signCrafted builds a depth-1 stateful signature at leaf index under the
// root in pk, with the WOTS+C part signed by wotsCSign for that position, or
// with the given counter and zero chain values when counter is set.
func signCrafted(t *testing.T, sk *PrivateKey, pk *PublicKey, h *hasher,
	index uint64, sibling node, msg []byte, counter *uint16) []byte {

	t.Helper()

	const height = FXMSSHeight - 1
	var r node
	m := [][]byte{contextPrefix(nil), nil, pk.slRoot[:], msg}
	digest := hMsgSF(&r, &pk.pkSeed, &pk.sfRoot, height, index, m)

	sig := []byte{height}
	sig = append(sig, r[:]...)
	sig = append(sig, byte(index))
	if counter == nil {
		var err error
		sig, err = h.wotsCSign(sig, &digest, &sk.leaf, height, index)
		if err != nil {
			t.Fatalf("wotsCSign: %v", err)
		}
	} else {
		sig = append(sig, byte(*counter>>8), byte(*counter))
		sig = append(sig, make([]byte, wotsCChainsSize)...)
	}

	return append(sig, sibling[:]...)
}

// TestVerifyRejectsOutOfRangeIndex folds a crafted sf_root over the WOTS+C
// key at index 2 of depth 1, a position that does not exist, and signs with
// that key. Everything but the index range is consistent, so only the range
// check can reject it.
func TestVerifyRejectsOutOfRangeIndex(t *testing.T) {
	t.Parallel()

	sk, h := craftedStatefulKey(t)
	const index = 2
	sibling := node{0x77}

	leaf := h.wotsCPubKey(&sk.leaf, FXMSSHeight-1, index)
	adrs := fxmssTreeAddr(FXMSSHeight, index>>1)
	pk := sk.pub
	pk.sfRoot = h.h2(&adrs, &leaf, &sibling)

	msg := []byte("m")
	sig := signCrafted(t, sk, &pk, h, index, sibling, msg, nil)
	if Verify(msg, sig, nil, &pk) {
		t.Fatalf("signature at an out-of-range leaf index verified")
	}
}

// TestVerifyRejectsFailedCounterUnderCraftedRoot folds a crafted sf_root
// over an all-zero leaf, the value a failed WOTS+C check would leave if the
// verifier carried on, and signs with a counter that fails the constant sum.
// Only the propagation of that failure can reject it.
func TestVerifyRejectsFailedCounterUnderCraftedRoot(t *testing.T) {
	t.Parallel()

	sk, h := craftedStatefulKey(t)
	const index = 1
	sibling := node{0x33}

	var zero node
	adrs := fxmssTreeAddr(FXMSSHeight, 0)
	pk := sk.pub
	pk.sfRoot = h.h2(&adrs, &sibling, &zero)

	msg := []byte("m")
	var r node
	m := [][]byte{contextPrefix(nil), nil, pk.slRoot[:], msg}
	digest := hMsgSF(&r, &pk.pkSeed, &pk.sfRoot, FXMSSHeight-1, index, m)
	var bad uint16
	for c := range 1 << 16 {
		if _, ok := h.wotsCMapDigest(
			&digest, FXMSSHeight-1, index, uint16(c),
		); !ok {
			bad = uint16(c)
			break
		}
	}

	sig := signCrafted(t, sk, &pk, h, index, sibling, msg, &bad)
	if Verify(msg, sig, nil, &pk) {
		t.Fatalf("signature with a failing counter verified")
	}
}
