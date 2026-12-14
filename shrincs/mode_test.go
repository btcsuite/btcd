package shrincs_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/shrincs"
)

// zeroRoot is the root that disables a path, written out here rather than
// taken from the package so that the test pins it.
var zeroRoot = make([]byte, 16)

// The public keys of the two one-sided test keys. They pin the derivation
// of a one-sided key's sk_seed, which no other test would notice changing.
const (
	statefulOnlyPubKey = "0c12832c261ef2af43234db025e66267" +
		"00000000000000000000000000000000" +
		"50105125b329e3dd6ad123b4e39edc54"
	statelessOnlyPubKey = "b848e0f4efc72eaf21889324999aa117" +
		"9bab17455bae653d47e47e6041465bb5" +
		"00000000000000000000000000000000"
)

// TestStatefulKey checks that a stateful-only key signs every leaf of its
// layout, refuses every stateless signature, survives serialization, and
// has a zero stateless root.
func TestStatefulKey(t *testing.T) {
	msg, ctx := []byte("message"), []byte("ctx")

	for _, cached := range []bool{false, true} {
		var opts []shrincs.KeyOption
		if cached {
			opts = append(opts, shrincs.WithNodeCache())
		}

		sk, err := shrincs.GenerateStatefulKey(
			seedFor("stateful-only"), shrincs.Unbalanced(3), opts...,
		)
		if err != nil {
			t.Fatalf("GenerateStatefulKey: %v", err)
		}
		pk := sk.PubKey()

		if sk.Mode() != shrincs.ModeStatefulOnly ||
			pk.Mode() != shrincs.ModeStatefulOnly {

			t.Fatalf("modes %v and %v, want stateful-only",
				sk.Mode(), pk.Mode())
		}

		b := pk.Serialize()
		if !bytes.Equal(b[16:32], zeroRoot) {
			t.Fatalf("sl_root %x, want zero", b[16:32])
		}
		if got := hex.EncodeToString(b); got != statefulOnlyPubKey {
			t.Fatalf("public key %s, want %s", got,
				statefulOnlyPubKey)
		}

		parsed, err := shrincs.ParsePrivateKey(sk.Serialize())
		if err != nil {
			t.Fatalf("ParsePrivateKey: %v", err)
		}
		if parsed.Mode() != shrincs.ModeStatefulOnly {
			t.Fatalf("parsed mode %v", parsed.Mode())
		}

		for ctr := uint64(0); ctr <= 3; ctr++ {
			sig := mustSign(t, sk, msg, ctx,
				shrincs.WithStateCounter(ctr))
			if !shrincs.Verify(msg, sig, ctx, pk) {
				t.Fatalf("counter %d: signature rejected", ctr)
			}

			again := mustSign(t, parsed, msg, ctx,
				shrincs.WithStateCounter(ctr))
			if !bytes.Equal(sig, again) {
				t.Fatalf("counter %d: parsed key signs "+
					"differently", ctr)
			}
		}

		// The refusals must hold for a parsed key with a cache, too.
		if err := parsed.BuildNodeCache(); err != nil {
			t.Fatalf("BuildNodeCache: %v", err)
		}

		for _, key := range []*shrincs.PrivateKey{sk, parsed} {
			_, err := key.Sign(msg, ctx)
			if !errors.Is(err, shrincs.ErrStatelessDisabled) {
				t.Fatalf("no counter: got %v", err)
			}

			_, err = key.Sign(msg, ctx, shrincs.WithStateCounter(4))
			if !errors.Is(err, shrincs.ErrStatelessDisabled) {
				t.Fatalf("counter past the tree: got %v", err)
			}
		}
	}
}

// TestStatelessKey checks that a stateless-only key signs statelessly,
// refuses every stateful signature, survives serialization, and has a zero
// stateful root.
func TestStatelessKey(t *testing.T) {
	msg, ctx := []byte("message"), []byte("ctx")

	sk, err := shrincs.GenerateStatelessKey(seedFor("stateless-only"))
	if err != nil {
		t.Fatalf("GenerateStatelessKey: %v", err)
	}
	pk := sk.PubKey()

	if sk.Mode() != shrincs.ModeStatelessOnly ||
		pk.Mode() != shrincs.ModeStatelessOnly {

		t.Fatalf("modes %v and %v, want stateless-only",
			sk.Mode(), pk.Mode())
	}

	b := pk.Serialize()
	if !bytes.Equal(b[32:48], zeroRoot) {
		t.Fatalf("sf_root %x, want zero", b[32:48])
	}
	if got := hex.EncodeToString(b); got != statelessOnlyPubKey {
		t.Fatalf("public key %s, want %s", got, statelessOnlyPubKey)
	}

	sig := mustSign(t, sk, msg, ctx)
	if len(sig) != shrincs.StatelessSignatureSize {
		t.Fatalf("signature is %d bytes", len(sig))
	}
	if !shrincs.Verify(msg, sig, ctx, pk) {
		t.Fatal("signature rejected")
	}

	parsed, err := shrincs.ParsePrivateKey(sk.Serialize())
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	if parsed.Mode() != shrincs.ModeStatelessOnly {
		t.Fatalf("parsed mode %v", parsed.Mode())
	}
	if !bytes.Equal(mustSign(t, parsed, msg, ctx), sig) {
		t.Fatal("parsed key signs differently")
	}

	// The placeholder layout is too small to cache, so building a cache
	// does nothing and never compares its leaf to the disabled root.
	if err := parsed.BuildNodeCache(); err != nil {
		t.Fatalf("BuildNodeCache: %v", err)
	}

	for _, key := range []*shrincs.PrivateKey{sk, parsed} {
		_, err := key.Sign(msg, ctx, shrincs.WithStateCounter(0))
		if !errors.Is(err, shrincs.ErrStatefulDisabled) {
			t.Fatalf("stateful request: got %v", err)
		}
	}
}

// TestModesFromOneSeedShareNoTree checks that keys of different modes made
// from the same seed use different secret trees. If the stateful half of an
// ordinary key and of a stateful-only key were the same, signing counter 0
// under each would use one WOTS+C key on two messages.
func TestModesFromOneSeedShareNoTree(t *testing.T) {
	seed := seedFor("one seed")
	tr := shrincs.Unbalanced(2)

	both := mustKey(t, "one seed", tr).PubKey().Serialize()

	stateful, err := shrincs.GenerateStatefulKey(seed, tr)
	if err != nil {
		t.Fatalf("GenerateStatefulKey: %v", err)
	}
	stateless, err := shrincs.GenerateStatelessKey(seed)
	if err != nil {
		t.Fatalf("GenerateStatelessKey: %v", err)
	}

	if bytes.Equal(both[32:48], stateful.PubKey().Serialize()[32:48]) {
		t.Fatal("stateful-only key shares the ordinary key's " +
			"stateful tree")
	}
	if bytes.Equal(both[16:32], stateless.PubKey().Serialize()[16:32]) {
		t.Fatal("stateless-only key shares the ordinary key's " +
			"stateless tree")
	}

	if m := mustKey(t, "one seed", tr).Mode(); m != shrincs.ModeBoth {
		t.Fatalf("ordinary key has mode %v", m)
	}
}
