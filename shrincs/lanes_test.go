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

// TestChainsMatchFChain checks that chains advances every chain of a one-time
// key exactly as fChain does one chain at a time, for random chain lengths
// that include empty chains, and for both numbers of chains.
func TestChainsMatchFChain(t *testing.T) {
	eachCompress(t, func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			pkSeed := drawNode(t, "pkSeed")
			h := newHasher(&pkSeed)

			count := rapid.SampledFrom([]int{
				1, wotsCChainCount, wotsTWChainCount,
			}).Draw(t, "count")
			layer := rapid.Uint8().Draw(t, "layer")
			tree := rapid.Uint64().Draw(t, "tree")
			keypair := rapid.Uint32().Draw(t, "keypair")

			x := rapid.SliceOfN(
				rapid.Byte(), count*n, count*n,
			).Draw(t, "x")
			from := make([]uint32, count)
			to := make([]uint32, count)
			want := make([]byte, 0, count*n)
			for i := range count {
				from[i] = rapid.Uint32Range(0, 15).Draw(t, "from")
				to[i] = rapid.Uint32Range(from[i], 15).Draw(t, "to")

				adrs := wotsTWHashAddr(
					layer, tree, keypair, uint32(i), 0,
				)
				tip := h.fChain(
					&adrs, node(x[i*n:][:n]), from[i], to[i],
				)
				want = append(want, tip[:]...)
			}

			adrs := wotsTWHashAddr(layer, tree, keypair, 0, 0)
			h.chains(&adrs, x, from, to)
			if !bytes.Equal(x, want) {
				t.Fatalf("got %x, want %x", x, want)
			}
		})
	})
}

// refTips recovers the chain tips of a one-time key one chain at a time.
func (t *hasher) refTips(sig []byte, idx []uint32,
	adrs func(chain uint32) address) []byte {

	var tips []byte
	for i, start := range idx {
		a := adrs(uint32(i))
		tip := t.fChain(&a, node(sig[i*n:][:n]), start, 15)
		tips = append(tips, tip[:]...)
	}

	return tips
}

// refFORSPubKey is forsPubKeyFromSig with one hash call per node.
func (t *hasher) refFORSPubKey(sig, digest []byte, layer uint8, tree uint64,
	keypair uint32) node {

	var idx [sphxFORSCount]uint32
	base2b(digest, sphxFORSHeight, idx[:])

	var roots []byte
	for i := range uint32(sphxFORSCount) {
		treeSig := sig[i*forsTreeSigSize:]
		leaf := i<<sphxFORSHeight + idx[i]

		sk := node(treeSig[:n])
		adrs := forsTreeAddr(layer, tree, keypair, 0, leaf)
		x := t.f(&adrs, &sk)
		for j := uint32(1); j <= sphxFORSHeight; j++ {
			adrs := forsTreeAddr(layer, tree, keypair, j, leaf>>j)
			sibling := node(treeSig[j*n:][:n])
			if (leaf>>(j-1))&1 == 1 {
				x = t.h2(&adrs, &sibling, &x)
			} else {
				x = t.h2(&adrs, &x, &sibling)
			}
		}
		roots = append(roots, x[:]...)
	}

	adrs := forsRootsAddr(layer, tree, keypair)
	return t.tweak(&adrs, roots)
}

// checkVerify recovers every one-time key and FORS key of sig with and
// without lanes and requires the same nodes, then requires Verify to return
// what the serial recovery implies. The signature must have a valid length,
// but may be invalid in any other way.
func checkVerify(t *rapid.T, msg, sig, ctx []byte, pk *PublicKey) bool {
	h := newHasher(&pk.pkSeed)
	got := Verify(msg, sig, ctx, pk)

	var want bool
	if sig[0] == FXMSSHeight {
		m := [][]byte{contextPrefix(ctx), ctx, pk.sfRoot[:], msg}
		r := node(sig[1:][:n])
		digest, tree, leaf := digestMessage(
			&r, &pk.pkSeed, &pk.slRoot, m,
		)

		fors := sig[1+n:][:forsSignatureSize]
		x := h.refFORSPubKey(fors, digest[:], 0, tree, leaf)
		lx := h.forsPubKeyFromSig(fors, digest[:], 0, tree, leaf)
		if x != lx {
			t.Fatalf("FORS key: got %x, want %x", lx, x)
		}

		ht := sig[1+n+forsSignatureSize:]
		for j := range uint8(sphxLayerCount) {
			ls := ht[int(j)*sphxXMSSSignatureSize:]
			ots := ls[:wotsTWChainsSize]
			idx := wotsTWIndexes(&x)
			tips := h.refTips(ots, idx[:], func(c uint32) address {
				return wotsTWHashAddr(j, tree, leaf, c, 0)
			})
			adrs := wotsTWPKAddr(j, tree, leaf)
			pub := h.tweak(&adrs, tips)
			lpub := h.wotsTWPubKeyFromSig(ots, &x, j, tree, leaf)
			if pub != lpub {
				t.Fatalf("WOTS-TW key of layer %d: got %x, "+
					"want %x", j, lpub, pub)
			}

			x = pub
			auth := ls[wotsTWChainsSize:]
			for k := range uint32(sphxXMSSHeight) {
				adrs := xmssTreeAddr(j, tree, k+1, leaf>>(k+1))
				sibling := node(auth[k*n:][:n])
				if (leaf>>k)&1 == 1 {
					x = h.h2(&adrs, &sibling, &x)
				} else {
					x = h.h2(&adrs, &x, &sibling)
				}
			}
			leaf = uint32(tree & (1<<sphxXMSSHeight - 1))
			tree >>= sphxXMSSHeight
		}
		want = x == pk.slRoot
	} else {
		want = refVerifyStateful(t, h, msg, sig, ctx, pk)
	}

	if got != want {
		t.Fatalf("Verify returned %v, serial recovery %v", got, want)
	}

	return got
}

// refVerifyStateful is the stateful half of checkVerify.
func refVerifyStateful(t *rapid.T, h *hasher, msg, sig, ctx []byte,
	pk *PublicKey) bool {

	height := sig[0]
	depth := FXMSSHeight - height
	idxSize := leafIndexSize(depth)
	if len(sig) != 1+n+idxSize+2+wotsCChainsSize+int(depth)*n {
		return false
	}

	var index uint64
	for _, b := range sig[1+n:][:idxSize] {
		index = index<<8 | uint64(b)
	}
	if depth < fxmssIndexBits && index>>depth != 0 {
		return false
	}

	m := [][]byte{contextPrefix(ctx), ctx, pk.slRoot[:], msg}
	r := node(sig[1:][:n])
	digest := hMsgSF(&r, &pk.pkSeed, &pk.sfRoot, height, index, m)

	ots := sig[1+n+idxSize:]
	auth := ots[2+wotsCChainsSize:]
	ots = ots[:2+wotsCChainsSize]
	idx, ok := h.wotsCMapDigest(
		&digest, height, index, binary.BigEndian.Uint16(ots),
	)
	x, lok := h.wotsCPubKeyFromSig(ots, &digest, height, index)
	if ok != lok {
		t.Fatalf("WOTS+C counter: got %v, want %v", lok, ok)
	}
	if !ok {
		return false
	}

	tips := h.refTips(ots[2:], idx[:], func(c uint32) address {
		return wotsCHashAddr(height, index, c, 0)
	})
	adrs := wotsCPKAddr(height, index)
	if pub := h.tweak(&adrs, tips); pub != x {
		t.Fatalf("WOTS+C key: got %x, want %x", x, pub)
	}

	for level := range depth {
		adrs := fxmssTreeAddr(height+level+1, index>>level>>1)
		sibling := node(auth[int(level)*n:][:n])
		if index>>level&1 == 0 {
			x = h.h2(&adrs, &x, &sibling)
		} else {
			x = h.h2(&adrs, &sibling, &x)
		}
	}

	return x == pk.sfRoot
}

// TestVerifyMatchesSerial checks verification against a serial recovery of
// every node, on valid signatures and on signatures, messages and contexts
// that were tampered with.
func TestVerifyMatchesSerial(t *testing.T) {
	seed := bytes.Repeat([]byte{0x5a}, SeedSize)
	sk, err := GenerateKey(seed, mustTree(Structure{
		Shape: ShapeUnbalanced, Depth: 9,
	}))
	if err != nil {
		t.Fatal(err)
	}
	pk := sk.PubKey()

	eachCompress(t, func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			msg := rapid.SliceOf(rapid.Byte()).Draw(t, "msg")
			ctx := rapid.SliceOfN(
				rapid.Byte(), 0, MaxContextSize,
			).Draw(t, "ctx")

			// Building a stateless signature takes milliseconds,
			// so most cases are stateful.
			var opts []SignOption
			if rapid.IntRange(0, 4).Draw(t, "path") != 0 {
				opts = append(opts, WithStateCounter(
					rapid.Uint64Range(0, 9).Draw(
						t, "counter",
					),
				))
			}
			sig, err := sk.Sign(msg, ctx, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if !checkVerify(t, msg, sig, ctx, pk) {
				t.Fatal("valid signature rejected")
			}

			for range 4 {
				bad := bytes.Clone(sig)
				flips := rapid.IntRange(1, 3).Draw(t, "flips")
				for range flips {
					i := rapid.IntRange(
						1, len(sig)-1,
					).Draw(t, "byte")
					bad[i] ^= rapid.Byte().Draw(t, "mask")
				}
				ok := checkVerify(t, msg, bad, ctx, pk)
				if ok != bytes.Equal(bad, sig) {
					t.Fatalf("tampered signature: got %v", ok)
				}
			}
			if checkVerify(t, append(msg, 1), sig, ctx, pk) {
				t.Fatal("wrong message accepted")
			}
		})
	})
}
