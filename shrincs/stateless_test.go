package shrincs

import (
	"bytes"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"
)

// This file keeps the serial stateless signer that sphxSign replaced, as a
// reference the parallel signer is checked against, and benchmarks the
// stateless path.

// refSignStateless is the serial definition of signStateless: it computes
// every authentication path node by recursion and recovers each root from
// the signature it has just written.
func refSignStateless(sk *PrivateKey, msg, ctx []byte, auxRand *node) []byte {
	pkSeed := &sk.pub.pkSeed
	m := [][]byte{contextPrefix(ctx), ctx, sk.pub.sfRoot[:], msg}

	optRand := pkSeed
	if auxRand != nil {
		optRand = auxRand
	}

	r := prfMsgSL(&sk.skPRF, optRand, m)
	forsDigest, tree, leaf := digestMessage(&r, pkSeed, &sk.pub.slRoot, m)

	t := newHasher(pkSeed)

	sig := make([]byte, 0, StatelessSignatureSize)
	sig = append(sig, FXMSSHeight)
	sig = append(sig, r[:]...)

	forsStart := len(sig)
	sig = t.forsSign(sig, forsDigest[:], &sk.skSeed, 0, tree, leaf)
	forsPK := t.forsPubKeyFromSig(
		sig[forsStart:], forsDigest[:], 0, tree, leaf,
	)

	return t.hypertreeSign(sig, &forsPK, &sk.skSeed, tree, leaf)
}

// xmssSign signs a 16-byte message with WOTS-TW keypair `keypair` of the
// XMSS tree at (layer, tree) and appends the authentication path.
func (t *hasher) xmssSign(sig []byte, msg, skSeed *node, keypair uint32,
	layer uint8, tree uint64) []byte {

	sig = t.wotsTWSign(sig, msg, skSeed, layer, tree, keypair)
	for j := range uint32(sphxXMSSHeight) {
		sibling := t.xmssNode(skSeed, (keypair>>j)^1, j, layer, tree)
		sig = append(sig, sibling[:]...)
	}

	return sig
}

// hypertreeSign signs a 16-byte message through every hypertree layer,
// starting from leaf `leaf` of bottom-layer tree `tree`.
func (t *hasher) hypertreeSign(sig []byte, msg, skSeed *node, tree uint64,
	leaf uint32) []byte {

	m := *msg
	for j := range uint8(sphxLayerCount) {
		start := len(sig)
		sig = t.xmssSign(sig, &m, skSeed, leaf, j, tree)
		m = t.xmssRootFromSig(leaf, sig[start:], &m, j, tree)
		leaf = uint32(tree & (1<<sphxXMSSHeight - 1))
		tree >>= sphxXMSSHeight
	}

	return sig
}

// forsNode computes the FORS node at forest-wide (index, height) for FORS
// keypair `keypair` under the XMSS tree at (layer, tree).
func (t *hasher) forsNode(skSeed *node, index, height uint32, layer uint8,
	tree uint64, keypair uint32) node {

	if height == 0 {
		prfAdrs := forsPRFAddr(layer, tree, keypair, index)
		sk := t.prf(&prfAdrs, skSeed)
		leafAdrs := forsTreeAddr(layer, tree, keypair, 0, index)

		return t.f(&leafAdrs, &sk)
	}

	left := t.forsNode(skSeed, index<<1, height-1, layer, tree, keypair)
	right := t.forsNode(skSeed, index<<1+1, height-1, layer, tree, keypair)
	adrs := forsTreeAddr(layer, tree, keypair, height, index)

	return t.h2(&adrs, &left, &right)
}

// forsSign signs a FORS digest and appends the signature to sig.
func (t *hasher) forsSign(sig []byte, digest []byte, skSeed *node,
	layer uint8, tree uint64, keypair uint32) []byte {

	var idx [sphxFORSCount]uint32
	base2b(digest, sphxFORSHeight, idx[:])

	for i := range uint32(sphxFORSCount) {
		leaf := i<<sphxFORSHeight + idx[i]

		adrs := forsPRFAddr(layer, tree, keypair, leaf)
		sk := t.prf(&adrs, skSeed)
		sig = append(sig, sk[:]...)

		for j := range uint32(sphxFORSHeight) {
			sibling := t.forsNode(
				skSeed, (leaf>>j)^1, j, layer, tree, keypair,
			)
			sig = append(sig, sibling[:]...)
		}
	}

	return sig
}

// benchStatelessKey returns a serialized balanced key for the stateless
// benchmarks. The FXMSS layout does not affect the stateless path.
func benchStatelessKey(b *testing.B) []byte {
	sk, err := GenerateKey(cacheTestSeed(), mustTree(Structure{
		Shape: ShapeBalanced, Depth: 1,
	}))
	if err != nil {
		b.Fatal(err)
	}

	return sk.Serialize()
}

// BenchmarkSignStatelessParsed signs statelessly with a parsed key. The
// first case parses a fresh key for every signature, so it measures the
// first signature a parsed key makes; the later case reuses one key.
func BenchmarkSignStatelessParsed(b *testing.B) {
	raw := benchStatelessKey(b)

	b.Run("first", func(b *testing.B) {
		for b.Loop() {
			sk, err := ParsePrivateKey(raw)
			if err != nil {
				b.Fatal(err)
			}
			sk.signStateless([]byte("msg"), nil, nil)
		}
	})

	b.Run("later", func(b *testing.B) {
		sk, err := ParsePrivateKey(raw)
		if err != nil {
			b.Fatal(err)
		}
		sk.signStateless([]byte("msg"), nil, nil)
		for b.Loop() {
			sk.signStateless([]byte("msg"), nil, nil)
		}
	})
}

// statelessCase is one random input to the stateless signer.
type statelessCase struct {
	raw     []byte
	msg     []byte
	ctx     []byte
	auxRand *[16]byte
}

// randomStatelessCase draws a random key, message, context and, half the
// time, aux randomness.
func randomStatelessCase(t *testing.T, rng *rand.Rand) statelessCase {
	t.Helper()

	seed := make([]byte, SeedSize)
	for i := range seed {
		seed[i] = byte(rng.Uint32())
	}
	sk, err := GenerateKey(seed, mustTree(Structure{
		Shape: ShapeBalanced, Depth: uint8(1 + rng.IntN(3)),
	}))
	if err != nil {
		t.Fatal(err)
	}

	c := statelessCase{
		raw: sk.Serialize(),
		msg: make([]byte, rng.IntN(200)),
		ctx: make([]byte, rng.IntN(MaxContextSize+1)),
	}
	for i := range c.msg {
		c.msg[i] = byte(rng.Uint32())
	}
	for i := range c.ctx {
		c.ctx[i] = byte(rng.Uint32())
	}
	if rng.IntN(2) == 0 {
		var aux [16]byte
		for i := range aux {
			aux[i] = byte(rng.Uint32())
		}
		c.auxRand = &aux
	}

	return c
}

// sign signs the case with sk through Sign.
func (c *statelessCase) sign(t *testing.T, sk *PrivateKey) []byte {
	var opts []SignOption
	if c.auxRand != nil {
		opts = append(opts, WithAuxRand(*c.auxRand))
	}
	sig, err := sk.Sign(c.msg, c.ctx, opts...)
	if err != nil {
		t.Error(err)
	}

	return sig
}

// ref signs the case with the serial reference signer.
func (c *statelessCase) ref(t *testing.T, sk *PrivateKey) []byte {
	var aux *node
	if c.auxRand != nil {
		a := node(*c.auxRand)
		aux = &a
	}

	return refSignStateless(sk, c.msg, c.ctx, aux)
}

// mustParse parses a serialized key or fails the test.
func mustParse(t *testing.T, raw []byte) *PrivateKey {
	t.Helper()

	sk, err := ParsePrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}

	return sk
}

// TestStatelessMatchesSerial checks that Sign returns the bytes of the
// serial reference signer for random keys, messages, contexts and aux
// randomness, with one CPU and with many. Each setting signs twice with a
// freshly parsed key, so the second signature runs on whatever state the
// first left in the key.
func TestStatelessMatchesSerial(t *testing.T) {
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 0))

	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(0))

	for range 4 {
		c := randomStatelessCase(t, rng)
		want := c.ref(t, mustParse(t, c.raw))

		for _, procs := range []int{1, 16} {
			runtime.GOMAXPROCS(procs)

			// A fresh parsed key, then a second signature from
			// the same key.
			sk := mustParse(t, c.raw)
			for range 2 {
				if got := c.sign(t, sk); !bytes.Equal(got, want) {
					t.Fatalf("GOMAXPROCS %d: signature "+
						"differs from the serial one", procs)
				}
			}
		}
	}
}

// TestStatelessConcurrentSign signs from many goroutines with one freshly
// parsed key, so that they race to its first signature, and checks every
// signature against the serial reference.
func TestStatelessConcurrentSign(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 7))

	base := randomStatelessCase(t, rng)
	refKey := mustParse(t, base.raw)

	cases := make([]statelessCase, 3)
	want := make([][]byte, len(cases))
	for i := range cases {
		c := randomStatelessCase(t, rng)
		c.raw = base.raw
		cases[i] = c
		want[i] = c.ref(t, refKey)
	}

	sk := mustParse(t, base.raw)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for k := range 2 {
				i := (g + k) % len(cases)
				got := cases[i].sign(t, sk)
				if !bytes.Equal(got, want[i]) {
					t.Errorf("goroutine %d case %d: wrong "+
						"signature", g, i)
				}
			}
		})
	}
	wg.Wait()
}

// xmssNode computes the node at (index, height) of the XMSS tree at
// (layer, tree), by the recursion that defines it. The package builds these
// trees from leaves computed in parallel, and the tests compare against
// this.
func (t *hasher) xmssNode(skSeed *node, index, height uint32, layer uint8,
	tree uint64) node {

	if height == 0 {
		return t.wotsTWPubKey(skSeed, layer, tree, index)
	}

	left := t.xmssNode(skSeed, index<<1, height-1, layer, tree)
	right := t.xmssNode(skSeed, index<<1+1, height-1, layer, tree)
	adrs := xmssTreeAddr(layer, tree, height, index)

	return t.h2(&adrs, &left, &right)
}
