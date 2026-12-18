package shrincs

import (
	"bytes"
	"errors"
	"testing"

	"pgregory.net/rapid"
)

// drawSeed draws a 48-byte key seed.
func drawSeed(t *rapid.T, label string) []byte {
	return rapid.SliceOfN(rapid.Byte(), SeedSize, SeedSize).Draw(t, label)
}

// TestCachedSignerAnyCounterOrder signs with a cached key under counters in
// an arbitrary order, with repeats and jumps between bottom subtrees, and
// checks every signature against the uncached signer. Jumps make the cache
// abandon background builds of the next subtree and take finished ones, so
// this pins that a prefetched subtree is only ever used for the subtree it
// was built for.
func TestCachedSignerAnyCounterOrder(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		tr := drawTree(t, 5, "tree")
		last, ok := tr.MaxStateCounter()
		if !ok {
			t.Skip("layout has no stateful leaf")
		}
		seed := drawSeed(t, "seed")

		plain, err := GenerateKey(seed, tr)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		cached, err := ParsePrivateKey(plain.Serialize())
		if err != nil {
			t.Fatalf("ParsePrivateKey: %v", err)
		}
		bottom := rapid.IntRange(1, 3).Draw(t, "bottom")
		cached.cache, err = newNodeCache(
			&cached.pub.pkSeed, &cached.leaf, &cached.tree,
			uint8(bottom),
		)
		if err != nil {
			t.Fatalf("newNodeCache: %v", err)
		}

		ctrs := rapid.SliceOfN(
			rapid.Uint64Range(0, last), 1, 40,
		).Draw(t, "counters")

		msg, ctx := []byte("message"), []byte("ctx")
		for _, ctr := range ctrs {
			opt := WithStateCounter(ctr)
			want, err := plain.Sign(msg, ctx, opt)
			if err != nil {
				t.Fatalf("counter %d: %v", ctr, err)
			}
			got, err := cached.Sign(msg, ctx, opt)
			if err != nil {
				t.Fatalf("counter %d cached: %v", ctr, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("counter %d: cached signature differs",
					ctr)
			}
		}
	})
}

// TestSignaturesBindEverything signs with a key of any layout and mode and
// checks that the signature verifies for exactly the message, context and
// public key it was made for: changing any one of them makes it fail.
func TestSignaturesBindEverything(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		tr := drawTree(t, 4, "tree")
		seed := drawSeed(t, "seed")
		mode := rapid.SampledFrom([]Mode{
			ModeBoth, ModeStatefulOnly, ModeStatelessOnly,
		}).Draw(t, "mode")

		var (
			sk  *PrivateKey
			err error
		)
		switch mode {
		case ModeStatefulOnly:
			sk, err = GenerateStatefulKey(seed, tr)
			if errors.Is(err, ErrInvalidStructure) {
				t.Skip("stateful-only layout without a leaf")
			}

		case ModeStatelessOnly:
			sk, err = GenerateStatelessKey(seed)

		default:
			sk, err = GenerateKey(seed, tr)
		}
		if err != nil {
			t.Fatalf("generate %v key: %v", mode, err)
		}
		pk := sk.PubKey()
		if pk.Mode() != mode {
			t.Fatalf("public key mode %v, want %v", pk.Mode(), mode)
		}

		msg := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "msg")
		ctx := rapid.SliceOfN(rapid.Byte(), 0, MaxContextSize).Draw(
			t, "ctx",
		)

		// Stateless signatures are slow, so a stateful counter is
		// drawn most of the time when the key has the stateful path.
		var opts []SignOption
		last, hasLeaf := sk.tree.MaxStateCounter()
		stateful := mode != ModeStatelessOnly && hasLeaf &&
			(mode == ModeStatefulOnly ||
				rapid.IntRange(0, 3).Draw(t, "path") > 0)
		if stateful {
			ctr := rapid.Uint64Range(0, last).Draw(t, "ctr")
			opts = append(opts, WithStateCounter(ctr))
		}

		sig, err := sk.Sign(msg, ctx, opts...)
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		if stateful != (sig[0] != FXMSSHeight) {
			t.Fatalf("indicator %d for stateful = %v", sig[0],
				stateful)
		}
		if !Verify(msg, sig, ctx, pk) {
			t.Fatalf("signature does not verify")
		}

		otherMsg := append(bytes.Clone(msg), 0)
		if Verify(otherMsg, sig, ctx, pk) {
			t.Fatalf("signature verified for another message")
		}

		var otherCtx []byte
		if len(ctx) == 0 {
			otherCtx = []byte{0}
		} else {
			otherCtx = bytes.Clone(ctx)
			otherCtx[len(otherCtx)-1] ^= 1
		}
		if Verify(msg, sig, otherCtx, pk) {
			t.Fatalf("signature verified for another context")
		}

		// A public key differing in one bit of any of its three
		// fields must reject the signature.
		pkBytes := pk.Serialize()
		bit := rapid.IntRange(0, 8*PublicKeySize-1).Draw(t, "pkBit")
		pkBytes[bit/8] ^= 1 << (bit % 8)
		other, err := ParsePublicKey(pkBytes)
		if err != nil {
			t.Fatalf("ParsePublicKey: %v", err)
		}
		if Verify(msg, sig, ctx, other) {
			t.Fatalf("signature verified under public key bit %d "+
				"flipped", bit)
		}
	})
}

// TestParsedKeySignsTheSame checks that a key parsed from its serialized
// form, of any layout and mode, is the same key: it serializes to the same
// bytes and produces the same signatures.
func TestParsedKeySignsTheSame(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		tr := drawTree(t, 4, "tree")
		seed := drawSeed(t, "seed")

		var (
			sk  *PrivateKey
			err error
		)
		if rapid.Bool().Draw(t, "statefulOnly") {
			sk, err = GenerateStatefulKey(seed, tr)
			if errors.Is(err, ErrInvalidStructure) {
				t.Skip("stateful-only layout without a leaf")
			}
		} else {
			sk, err = GenerateKey(seed, tr)
		}
		if err != nil {
			t.Fatalf("generate: %v", err)
		}

		b := sk.Serialize()
		parsed, err := ParsePrivateKey(b)
		if err != nil {
			t.Fatalf("ParsePrivateKey: %v", err)
		}
		if !bytes.Equal(parsed.Serialize(), b) {
			t.Fatalf("serialization does not round-trip")
		}
		if parsed.Mode() != sk.Mode() {
			t.Fatalf("mode %v, want %v", parsed.Mode(), sk.Mode())
		}

		last, ok := tr.MaxStateCounter()
		if !ok {
			return
		}
		ctr := rapid.Uint64Range(0, last).Draw(t, "ctr")
		msg := []byte("message")
		want, err := sk.Sign(msg, nil, WithStateCounter(ctr))
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		got, err := parsed.Sign(msg, nil, WithStateCounter(ctr))
		if err != nil {
			t.Fatalf("parsed Sign: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("parsed key signs differently")
		}
	})
}
