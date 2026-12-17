package shrincs

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"pgregory.net/rapid"
)

// tweakDefinition is the tweakable hash exactly as the specification writes
// it: sha256(pk_seed || zeros(48) || adrs || m)[:16]. The hasher's fast path
// must agree with it on every input.
func tweakDefinition(pkSeed *node, adrsPrefix, m []byte) node {
	in := make([]byte, 0, sha256.BlockSize+len(adrsPrefix)+len(m))
	in = append(in, pkSeed[:]...)
	in = append(in, make([]byte, sha256.BlockSize-n)...)
	in = append(in, adrsPrefix...)
	in = append(in, m...)
	sum := sha256.Sum256(in)

	var out node
	copy(out[:], sum[:n])

	return out
}

// drawNode draws a random 16-byte node.
func drawNode(t *rapid.T, label string) node {
	var x node
	copy(x[:], rapid.SliceOfN(rapid.Byte(), n, n).Draw(t, label))

	return x
}

// TestHasherMatchesDefinition pins every hasher method against the plain
// SHA-256 definition on random inputs. The message lengths cover each length
// the package hashes (F, PRF, H, H_grind, the WOTS+C and WOTS-TW public key
// compressions and the FORS roots) and every length up to the largest, so
// each count of padded blocks and each position of the padding within the
// last block is exercised. One hasher is reused across calls of different
// lengths to catch padding left over in its buffer.
func TestHasherMatchesDefinition(t *testing.T) {
	fixedLens := []int{
		n, 2 * n, wotsCChainsSize, wotsTWChainsSize,
		sphxFORSCount * n,
	}

	rapid.Check(t, func(t *rapid.T) {
		pkSeed := drawNode(t, "pkSeed")
		h := newHasher(&pkSeed)

		var adrs address
		copy(adrs[:], rapid.SliceOfN(
			rapid.Byte(), addressSize, addressSize,
		).Draw(t, "adrs"))

		for i := range 4 {
			var mLen int
			if rapid.Bool().Draw(t, "fixed") {
				mLen = rapid.SampledFrom(fixedLens).Draw(
					t, "len",
				)
			} else {
				mLen = rapid.IntRange(
					0, maxTweakInput-addressSize,
				).Draw(t, "len")
			}
			m := rapid.SliceOfN(rapid.Byte(), mLen, mLen).Draw(
				t, "m",
			)

			got := h.tweak(&adrs, m)
			want := tweakDefinition(&pkSeed, adrs[:], m)
			if got != want {
				t.Fatalf("call %d: tweak with %d-byte m: "+
					"got %x, want %x", i, mLen, got, want)
			}
		}

		x, y := drawNode(t, "x"), drawNode(t, "y")

		if got, want := h.f(&adrs, &x),
			tweakDefinition(&pkSeed, adrs[:], x[:]); got != want {

			t.Fatalf("f: got %x, want %x", got, want)
		}
		if got, want := h.prf(&adrs, &x),
			tweakDefinition(&pkSeed, adrs[:], x[:]); got != want {

			t.Fatalf("prf: got %x, want %x", got, want)
		}

		pair := append(x[:], y[:]...)
		if got, want := h.h2(&adrs, &x, &y),
			tweakDefinition(&pkSeed, adrs[:], pair); got != want {

			t.Fatalf("h2: got %x, want %x", got, want)
		}

		var digest [32]byte
		copy(digest[:], rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(
			t, "digest",
		))
		counter := rapid.Uint16().Draw(t, "counter")

		var grind []byte
		grind = append(grind, digest[:]...)
		grind = append(grind, make([]byte, 8)...)
		grind = binary.BigEndian.AppendUint16(grind, counter)

		got := h.hGrind(&adrs, &digest, counter)
		want := tweakDefinition(&pkSeed, adrs[:grindAddrSize], grind)
		if got != want {
			t.Fatalf("hGrind: got %x, want %x", got, want)
		}
	})
}

// TestHasherEveryLength checks the tweakable hash at every message length
// the buffer allows, with fixed contents, so that no length is left to the
// chance of the random draws above.
func TestHasherEveryLength(t *testing.T) {
	pkSeed := node{0xa5}
	h := newHasher(&pkSeed)
	adrs := newAddress(7, 1<<40, slFORSRoots, 1, 2, 3)
	m := bytes.Repeat([]byte{0x3c}, maxTweakInput-addressSize)

	for mLen := 0; mLen <= len(m); mLen++ {
		got := h.tweak(&adrs, m[:mLen])
		want := tweakDefinition(&pkSeed, adrs[:], m[:mLen])
		if got != want {
			t.Fatalf("%d-byte m: got %x, want %x", mLen, got, want)
		}
	}
}

// fChain applies F to x for each step from start up to stop, with the step
// written into the last payload word of adrs, and returns the chain value
// at step stop. Both WOTS chain address types keep the step there, so for
// either one this equals calling f once per step with that address. The
// address prefix and the padding do not change along a chain, so they are
// written to the buffer once, and each step rewrites only the step word and
// the node. The step word of adrs itself is left unchanged. The package itself
// hashes chains side by side with chains, and fChain is the reference that the
// tests compare it against.
func (t *hasher) fChain(adrs *address, x node, start, stop uint32) node {
	copy(t.buf[:], adrs[:])
	padded := t.pad(addressSize + n)

	for j := start; j < stop; j++ {
		binary.BigEndian.PutUint32(t.buf[addressSize-4:addressSize], j)
		copy(t.buf[addressSize:], x[:])

		// This is the body of finish, repeated for the reason given
		// there.
		if err := t.restore.UnmarshalBinary(t.midstate[:]); err != nil {
			panic(err)
		}
		t.w.Write(t.buf[:padded])
		state, _ := t.save.AppendBinary(t.state[:0])
		copy(x[:], state[len(sha256Magic):])
	}

	return x
}

// wotsTWChain iterates a WOTS-TW chain from step start to step stop.
func (t *hasher) wotsTWChain(x node, start, stop uint32, layer uint8,
	tree uint64, keypair, chain uint32) node {

	adrs := wotsTWHashAddr(layer, tree, keypair, chain, 0)

	return t.fChain(&adrs, x, start, stop)
}

// TestFChainMatchesF checks that fChain equals one call of f per step with
// the step word set, for both WOTS chain address types and every range of
// steps a 4-bit chain uses, including the empty range.
func TestFChainMatchesF(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		pkSeed := drawNode(t, "pkSeed")
		h := newHasher(&pkSeed)
		x := drawNode(t, "x")

		start := rapid.Uint32Range(0, 15).Draw(t, "start")
		stop := rapid.Uint32Range(start, 15).Draw(t, "stop")

		var adrs address
		if rapid.Bool().Draw(t, "stateful") {
			adrs = wotsCHashAddr(
				rapid.Uint8().Draw(t, "height"),
				rapid.Uint64().Draw(t, "index"),
				rapid.Uint32().Draw(t, "chain"),
				rapid.Uint32().Draw(t, "step"),
			)
		} else {
			adrs = wotsTWHashAddr(
				rapid.Uint8().Draw(t, "layer"),
				rapid.Uint64().Draw(t, "tree"),
				rapid.Uint32().Draw(t, "keypair"),
				rapid.Uint32().Draw(t, "chain"),
				rapid.Uint32().Draw(t, "step"),
			)
		}
		orig := adrs

		want := x
		for j := start; j < stop; j++ {
			stepAdrs := adrs
			binary.BigEndian.PutUint32(stepAdrs[18:22], j)
			want = tweakDefinition(&pkSeed, stepAdrs[:], want[:])
		}

		// Leave a longer input's padding in the buffer first, so that
		// fChain must write its own.
		h.tweak(&adrs, make([]byte, wotsTWChainsSize))

		if got := h.fChain(&adrs, x, start, stop); got != want {
			t.Fatalf("steps %d to %d: got %x, want %x", start,
				stop, got, want)
		}
		if adrs != orig {
			t.Fatalf("fChain changed its address")
		}
	})
}
