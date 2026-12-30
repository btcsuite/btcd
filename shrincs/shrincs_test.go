package shrincs_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/shrincs"
	"pgregory.net/rapid"
)

// seedFor derives a deterministic 48-byte seed from a label.
func seedFor(label string) []byte {
	a := sha256.Sum256([]byte(label + "1"))
	b := sha256.Sum256([]byte(label + "2"))

	return append(a[:], b[:16]...)
}

// tree returns the layout of a prescribed structure, which must be valid.
func tree(s shrincs.Structure) shrincs.Tree {
	t, err := s.Tree()
	if err != nil {
		panic(err)
	}

	return t
}

// mustKey generates a key or fails the test.
func mustKey(t testing.TB, label string,
	tr shrincs.Tree) *shrincs.PrivateKey {

	t.Helper()

	sk, err := shrincs.GenerateKey(seedFor(label), tr)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	return sk
}

// mustSign signs or fails the test.
func mustSign(t testing.TB, sk *shrincs.PrivateKey, msg, ctx []byte,
	opts ...shrincs.SignOption) []byte {

	t.Helper()

	sig, err := sk.Sign(msg, ctx, opts...)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	return sig
}

// statefulSize is the length of a stateful signature from a leaf at depth.
func statefulSize(depth int) int {
	idx := (min(depth, 32) + 7) / 8
	return 1 + 16 + idx + 2 + 32*16 + depth*16
}

// TestEveryStatefulLeaf signs with every counter of a small balanced and a
// small unbalanced tree, as the reference test does, then checks that the
// next counter falls back to a stateless signature.
func TestEveryStatefulLeaf(t *testing.T) {
	t.Parallel()

	structures := []shrincs.Structure{
		{Shape: shrincs.ShapeBalanced, Depth: 4},
		{Shape: shrincs.ShapeUnbalanced, Depth: 16},
	}
	for _, s := range structures {
		sk := mustKey(t, "every-leaf", tree(s))
		pk := sk.PubKey()
		msg := []byte("foobar!")

		last, ok := tree(s).MaxStateCounter()
		if !ok {
			t.Fatalf("%+v has no stateful leaves", s)
		}

		for ctr := uint64(0); ctr <= last; ctr++ {
			sig := mustSign(t, sk, msg, nil, shrincs.WithStateCounter(ctr))

			// A balanced tree signs at its full depth. An
			// unbalanced one hands out depths 1, 2, ..., depth,
			// then depth again for the bottom-left leaf.
			depth := int(s.Depth)
			if s.Shape == shrincs.ShapeUnbalanced && ctr < last {
				depth = int(ctr) + 1
			}
			if len(sig) != statefulSize(depth) {
				t.Fatalf("%+v ctr %d: size %d, want %d", s, ctr,
					len(sig), statefulSize(depth))
			}
			if !shrincs.Verify(msg, sig, nil, pk) {
				t.Fatalf("%+v ctr %d: does not verify", s, ctr)
			}
		}

		sig := mustSign(t, sk, msg, nil, shrincs.WithStateCounter(last+1))
		if len(sig) != shrincs.StatelessSignatureSize {
			t.Fatalf("%+v past last counter: size %d", s, len(sig))
		}
		if !shrincs.Verify(msg, sig, nil, pk) {
			t.Fatalf("%+v fallback signature does not verify", s)
		}
	}
}

// TestLeafIndexWidth checks the four-byte cap on both sides of depth 32.
// The previous encoding kept growing up to eight bytes per index.
func TestLeafIndexWidth(t *testing.T) {
	t.Parallel()

	sk := mustKey(t, "index-width", shrincs.Unbalanced(255))
	msg := []byte("index")
	for _, depth := range []int{31, 32, 33, 255} {
		// Each counter selects the right leaf at the given depth.
		ctr := shrincs.WithStateCounter(uint64(depth - 1))
		sig := mustSign(t, sk, msg, nil, ctr)
		if len(sig) != statefulSize(depth) ||
			int(sig[0]) != 255-depth ||
			!bytes.Equal(sig[17:21], []byte{0, 0, 0, 1}) ||
			!shrincs.Verify(msg, sig, nil, sk.PubKey()) {

			t.Fatalf("depth %d: invalid signature or index", depth)
		}

		// The old format zero-extended the same big-endian index.
		if depth > 32 {
			extra := (min(depth, 64)+7)/8 - 4
			old := append(bytes.Clone(sig[:17]), make([]byte, extra)...)
			old = append(old, sig[17:]...)
			if shrincs.Verify(msg, old, nil, sk.PubKey()) {
				t.Fatalf("depth %d: old index width verified", depth)
			}
		}
	}
}

// TestStatelessSigning checks that stateless signing is deterministic
// without auxiliary randomness, that hedged signatures differ, and that both
// verify.
func TestStatelessSigning(t *testing.T) {
	t.Parallel()

	sk := mustKey(t, "stateless", tree(shrincs.Structure{
		Shape: shrincs.ShapeBalanced, Depth: 2,
	}))
	pk := sk.PubKey()
	msg := []byte("stateless")

	a := mustSign(t, sk, msg, nil)
	b := mustSign(t, sk, msg, nil)
	if !bytes.Equal(a, b) {
		t.Fatalf("deterministic stateless signing differs")
	}

	hedged := mustSign(t, sk, msg, nil, shrincs.WithAuxRand([16]byte{1}))
	if bytes.Equal(a, hedged) {
		t.Fatalf("hedged signature equals deterministic one")
	}

	for _, sig := range [][]byte{a, hedged} {
		if len(sig) != shrincs.StatelessSignatureSize {
			t.Fatalf("size %d", len(sig))
		}
		if sig[0] != shrincs.FXMSSHeight {
			t.Fatalf("indicator %d", sig[0])
		}
		if !shrincs.Verify(msg, sig, nil, pk) {
			t.Fatalf("stateless signature does not verify")
		}
	}
}

// TestInvalidInputs checks the error returns of the key and signing API.
func TestInvalidInputs(t *testing.T) {
	t.Parallel()

	good := shrincs.Structure{Shape: shrincs.ShapeUnbalanced, Depth: 1}

	if _, err := shrincs.GenerateKey(make([]byte, 47), tree(good)); !errors.Is(
		err, shrincs.ErrInvalidSeedSize) {

		t.Fatalf("short seed: %v", err)
	}

	badStructures := []shrincs.Structure{
		{Shape: 2, Depth: 1},
		{Shape: 255, Depth: 0},
		{Shape: shrincs.ShapeBalanced, Depth: shrincs.BXMSSMaxDepth + 1},
		{Shape: shrincs.ShapeBalanced, Depth: 255},
	}
	sk := mustKey(t, "invalid", tree(good))
	skBytes := sk.Serialize()
	for _, s := range badStructures {
		// No layout exists for these bytes, so there is nothing to
		// hand to GenerateKey.
		_, err := s.Tree()
		if !errors.Is(err, shrincs.ErrInvalidStructure) {
			t.Fatalf("Tree(%+v): %v", s, err)
		}

		mutated := bytes.Clone(skBytes)
		mutated[64], mutated[65] = byte(s.Shape), s.Depth
		_, err = shrincs.ParsePrivateKey(mutated)
		if !errors.Is(err, shrincs.ErrInvalidStructure) {
			t.Fatalf("ParsePrivateKey(%+v): %v", s, err)
		}
	}

	if _, err := shrincs.ParsePrivateKey(skBytes[:81]); !errors.Is(
		err, shrincs.ErrInvalidKeySize) {

		t.Fatalf("short private key: %v", err)
	}
	if _, err := shrincs.ParsePublicKey(make([]byte, 49)); !errors.Is(
		err, shrincs.ErrInvalidKeySize) {

		t.Fatalf("long public key: %v", err)
	}

	longCtx := make([]byte, shrincs.MaxContextSize+1)
	if _, err := sk.Sign(nil, longCtx); !errors.Is(
		err, shrincs.ErrContextTooLong) {

		t.Fatalf("long context: %v", err)
	}

	// Verify must reject an over-long context. That a wrapped length byte
	// cannot alias a shorter context is checked by
	// TestOverlongContextDoesNotAlias.
	sig := mustSign(t, sk, nil, longCtx[:255], shrincs.WithStateCounter(0))
	if !shrincs.Verify(nil, sig, longCtx[:255], sk.PubKey()) {
		t.Fatalf("max-length context does not verify")
	}
	if shrincs.Verify(nil, sig, longCtx, sk.PubKey()) {
		t.Fatalf("over-long context verified")
	}
}

// TestOverlongContextDoesNotAlias signs under the empty context a message
// laid out so that its bound message equals the one a 256-byte context would
// produce if its length byte wrapped to zero. Verify must still reject the
// 256-byte context.
func TestOverlongContextDoesNotAlias(t *testing.T) {
	t.Parallel()

	sk := mustKey(t, "alias", shrincs.Unbalanced(1))
	pk := sk.PubKey()
	pkBytes := pk.Serialize()
	msg := []byte("msg")
	tail := bytes.Repeat([]byte{0xa5}, 240)

	cases := []struct {
		name string
		root []byte
		opts []shrincs.SignOption
	}{
		// The stateful path binds sl_root, the stateless path sf_root.
		{"stateful", pkBytes[16:32],
			[]shrincs.SignOption{shrincs.WithStateCounter(0)}},
		{"stateless", pkBytes[32:48], nil},
	}
	for _, c := range cases {
		// 0x00 || 0x00 || root || tail || root || msg is the bound
		// message of both (inner, empty ctx) and (msg, longCtx).
		longCtx := append(bytes.Clone(c.root), tail...)
		inner := append(append(bytes.Clone(tail), c.root...), msg...)
		if len(longCtx) != shrincs.MaxContextSize+1 {
			t.Fatalf("context is %d bytes", len(longCtx))
		}

		sig := mustSign(t, sk, inner, nil, c.opts...)
		if !shrincs.Verify(inner, sig, nil, pk) {
			t.Fatalf("%s: signature does not verify", c.name)
		}
		if shrincs.Verify(msg, sig, longCtx, pk) {
			t.Fatalf("%s: 256-byte context aliased the empty "+
				"context", c.name)
		}
	}
}

// TestZeroStatefulRootRejectsGarbage checks that a signature failing the
// WOTS+C checks is rejected outright rather than compared as an all-zero
// root: a public key whose sf_root is zero must not accept arbitrary bytes.
func TestZeroStatefulRootRejectsGarbage(t *testing.T) {
	t.Parallel()

	pkBytes := bytes.Repeat([]byte{0x11}, shrincs.PublicKeySize)
	clear(pkBytes[32:])
	pk, err := shrincs.ParsePublicKey(pkBytes)
	if err != nil {
		t.Fatalf("ParsePublicKey: %v", err)
	}

	// A depth-1 signature: height, 16-byte R, one index byte, two counter
	// bytes, 32 chain values and one authentication node.
	sig := make([]byte, shrincs.StatefulSignatureSizeMin)
	sig[0] = shrincs.FXMSSHeight - 1
	sig[17] = 1
	for counter := range 16 {
		sig[19] = byte(counter)
		if shrincs.Verify([]byte("m"), sig, nil, pk) {
			t.Fatalf("counter %d verified under a zero sf_root",
				counter)
		}
	}
}

// TestKeySerializationRoundTrip checks that parsing undoes serializing for
// arbitrary key bytes with a valid structure, and that the public key is the
// private key with sk_seed, sk_prf and the structure removed. Key generation
// itself is covered by the reference vectors.
func TestKeySerializationRoundTrip(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		skBytes := rapid.SliceOfN(rapid.Byte(), 82, 82).Draw(t, "sk")
		skBytes[64] = byte(rapid.IntRange(0, 1).Draw(t, "shape"))
		maxDepth := shrincs.FXMSSHeight
		if shrincs.Shape(skBytes[64]) == shrincs.ShapeBalanced {
			maxDepth = shrincs.BXMSSMaxDepth
		}
		skBytes[65] = byte(rapid.IntRange(0, maxDepth).Draw(t, "depth"))

		sk, err := shrincs.ParsePrivateKey(skBytes)
		if err != nil {
			t.Fatalf("ParsePrivateKey: %v", err)
		}
		if !bytes.Equal(sk.Serialize(), skBytes) {
			t.Fatalf("private key round trip differs")
		}

		want := shrincs.Structure{
			Shape: shrincs.Shape(skBytes[64]), Depth: skBytes[65],
		}
		if sk.Structure() != want {
			t.Fatalf("structure %+v, want %+v", sk.Structure(), want)
		}

		pkBytes := sk.PubKey().Serialize()
		wantPK := append(bytes.Clone(skBytes[32:64]), skBytes[66:]...)
		if !bytes.Equal(pkBytes, wantPK) {
			t.Fatalf("public key is not a slice of the private key")
		}

		pk, err := shrincs.ParsePublicKey(pkBytes)
		if err != nil {
			t.Fatalf("ParsePublicKey: %v", err)
		}
		if !bytes.Equal(pk.Serialize(), pkBytes) {
			t.Fatalf("public key round trip differs")
		}
	})
}

// tamperFixture is a key with one stateful and one stateless signature on
// the same message, shared by the tamper tests.
type tamperFixture struct {
	pk        *shrincs.PublicKey
	msg, ctx  []byte
	stateful  []byte
	stateless []byte
}

var (
	fixtureOnce sync.Once
	fixture     tamperFixture
)

// getFixture builds the shared fixture once. It panics rather than failing
// a test, since a failure inside the Once would leave every other caller
// with a zero fixture.
func getFixture() *tamperFixture {
	fixtureOnce.Do(func() {
		sk, err := shrincs.GenerateKey(seedFor("tamper"), tree(shrincs.Structure{
			Shape: shrincs.ShapeUnbalanced, Depth: 12,
		}))
		if err != nil {
			panic(err)
		}

		msg, ctx := []byte("tamper"), []byte("ctx")
		stateful, err := sk.Sign(msg, ctx, shrincs.WithStateCounter(5))
		if err != nil {
			panic(err)
		}
		stateless, err := sk.Sign(msg, ctx)
		if err != nil {
			panic(err)
		}

		fixture = tamperFixture{
			pk:        sk.PubKey(),
			msg:       msg,
			ctx:       ctx,
			stateful:  stateful,
			stateless: stateless,
		}
	})

	return &fixture
}

// TestFlippedBitNeverVerifies flips one random bit of either signature and
// requires verification to fail.
func TestFlippedBitNeverVerifies(t *testing.T) {
	t.Parallel()

	f := getFixture()
	rapid.Check(t, func(t *rapid.T) {
		sig := f.stateful
		if rapid.Bool().Draw(t, "stateless") {
			sig = f.stateless
		}

		bit := rapid.IntRange(0, len(sig)*8-1).Draw(t, "bit")
		mutated := bytes.Clone(sig)
		mutated[bit/8] ^= 1 << (bit % 8)

		if shrincs.Verify(f.msg, mutated, f.ctx, f.pk) {
			t.Fatalf("signature with bit %d flipped verified", bit)
		}
	})
}

// TestResizedSignatureNeverVerifies truncates or extends either signature
// and requires verification to fail.
func TestResizedSignatureNeverVerifies(t *testing.T) {
	t.Parallel()

	f := getFixture()
	rapid.Check(t, func(t *rapid.T) {
		sig := f.stateful
		if rapid.Bool().Draw(t, "stateless") {
			sig = f.stateless
		}

		var mutated []byte
		if rapid.Bool().Draw(t, "truncate") {
			size := rapid.IntRange(0, len(sig)-1).Draw(t, "size")
			mutated = sig[:size]
		} else {
			extra := rapid.SliceOfN(rapid.Byte(), 1, 64).Draw(
				t, "extra",
			)
			mutated = append(bytes.Clone(sig), extra...)
		}

		if shrincs.Verify(f.msg, mutated, f.ctx, f.pk) {
			t.Fatalf("resized signature (%d bytes) verified",
				len(mutated))
		}
	})
}

// TestReplacedIndicatorNeverVerifies sets the indicator byte of either
// signature to every other value.
func TestReplacedIndicatorNeverVerifies(t *testing.T) {
	t.Parallel()

	f := getFixture()
	for _, sig := range [][]byte{f.stateful, f.stateless} {
		for b := range 256 {
			if byte(b) == sig[0] {
				continue
			}
			mutated := bytes.Clone(sig)
			mutated[0] = byte(b)
			if shrincs.Verify(f.msg, mutated, f.ctx, f.pk) {
				t.Fatalf("indicator %d verified", b)
			}
		}
	}
}

// TestBindingNeverVerifies changes the message, the context, or any single
// field of the public key, and requires both signatures to fail. Changing
// sl_root must break the stateful signature and changing sf_root must break
// the stateless one, since each path binds the other's root.
func TestBindingNeverVerifies(t *testing.T) {
	t.Parallel()

	f := getFixture()
	pkBytes := f.pk.Serialize()

	for _, sig := range [][]byte{f.stateful, f.stateless} {
		if !shrincs.Verify(f.msg, sig, f.ctx, f.pk) {
			t.Fatalf("fixture signature does not verify")
		}
		if shrincs.Verify([]byte("tamper!"), sig, f.ctx, f.pk) {
			t.Fatalf("signature verified for another message")
		}
		if shrincs.Verify(f.msg, sig, []byte("ctx2"), f.pk) {
			t.Fatalf("signature verified under another context")
		}
		if shrincs.Verify(f.msg, sig, nil, f.pk) {
			t.Fatalf("signature verified under the empty context")
		}

		for field := range 3 {
			mutated := bytes.Clone(pkBytes)
			mutated[field*16] ^= 0x80
			pk, err := shrincs.ParsePublicKey(mutated)
			if err != nil {
				t.Fatalf("ParsePublicKey: %v", err)
			}
			if shrincs.Verify(f.msg, sig, f.ctx, pk) {
				t.Fatalf("signature verified with public key "+
					"field %d changed", field)
			}
		}
	}
}

// TestOutOfRangeLeafIndexRejected crafts a stateful signature whose encoded
// leaf index does not fit in the leaf's depth, which the verifier must
// reject.
func TestOutOfRangeLeafIndexRejected(t *testing.T) {
	t.Parallel()

	f := getFixture()

	// Counter 5 of an unbalanced tree is the right child at depth 6, with
	// index 1 encoded in one byte at offset 17. Index 64 needs 7 bits.
	mutated := bytes.Clone(f.stateful)
	if mutated[17] != 1 {
		t.Fatalf("fixture leaf index %d, want 1", mutated[17])
	}
	mutated[17] = 64
	if shrincs.Verify(f.msg, mutated, f.ctx, f.pk) {
		t.Fatalf("out-of-range leaf index verified")
	}
}

// TestConcurrentVerify verifies the fixture signatures from many goroutines
// at once. Run under -race, it checks that Verify shares no mutable state.
func TestConcurrentVerify(t *testing.T) {
	t.Parallel()

	f := getFixture()

	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for i := range 16 {
		wg.Go(func() {
			sig := f.stateful
			if i%2 == 1 {
				sig = f.stateless
			}
			if !shrincs.Verify(f.msg, sig, f.ctx, f.pk) {
				errs <- "valid signature failed to verify"
			}
		})
	}
	wg.Wait()
	close(errs)

	for e := range errs {
		t.Fatal(e)
	}
}

// FuzzVerify feeds arbitrary signatures, messages and contexts to Verify,
// which must never panic and must reject every input except the fixture's
// own valid signatures.
func FuzzVerify(f *testing.F) {
	fx := getFixture()
	f.Add(fx.msg, fx.ctx, fx.stateful)
	f.Add(fx.msg, fx.ctx, fx.stateless)
	f.Add([]byte{}, []byte{}, []byte{})

	f.Fuzz(func(t *testing.T, msg, ctx, sig []byte) {
		ok := shrincs.Verify(msg, sig, ctx, fx.pk)

		valid := bytes.Equal(msg, fx.msg) && bytes.Equal(ctx, fx.ctx) &&
			(bytes.Equal(sig, fx.stateful) ||
				bytes.Equal(sig, fx.stateless))
		if ok != valid {
			t.Fatalf("Verify = %v for input that is valid = %v",
				ok, valid)
		}
	})
}

// Benchmarks for each operation.

func BenchmarkGenerateKeyUXMSS255(b *testing.B) {
	s := shrincs.Structure{Shape: shrincs.ShapeUnbalanced, Depth: 255}
	for b.Loop() {
		mustKey(b, "bench", tree(s))
	}
}

func BenchmarkSignStatefulBXMSS8(b *testing.B) {
	sk := mustKey(b, "bench", tree(shrincs.Structure{
		Shape: shrincs.ShapeBalanced, Depth: 8,
	}))
	for b.Loop() {
		mustSign(b, sk, []byte("msg"), nil, shrincs.WithStateCounter(7))
	}
}

func BenchmarkSignStateless(b *testing.B) {
	sk := mustKey(b, "bench", tree(shrincs.Structure{
		Shape: shrincs.ShapeBalanced, Depth: 1,
	}))
	for b.Loop() {
		mustSign(b, sk, []byte("msg"), nil)
	}
}

func BenchmarkVerifyStatefulBXMSS8(b *testing.B) {
	sk := mustKey(b, "bench", tree(shrincs.Structure{
		Shape: shrincs.ShapeBalanced, Depth: 8,
	}))
	sig := mustSign(b, sk, []byte("msg"), nil, shrincs.WithStateCounter(7))
	pk := sk.PubKey()
	for b.Loop() {
		shrincs.Verify([]byte("msg"), sig, nil, pk)
	}
}

func BenchmarkVerifyStateless(b *testing.B) {
	sk := mustKey(b, "bench", tree(shrincs.Structure{
		Shape: shrincs.ShapeBalanced, Depth: 1,
	}))
	sig := mustSign(b, sk, []byte("msg"), nil)
	pk := sk.PubKey()
	for b.Loop() {
		shrincs.Verify([]byte("msg"), sig, nil, pk)
	}
}
