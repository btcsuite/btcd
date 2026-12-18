package shrincs

import (
	"testing"
)

// benchSeed is a fixed pk_seed for the hasher micro-benchmarks.
var benchSeed = node{
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
}

// benchSink keeps the compiler from discarding benchmark results.
var benchSink node

// BenchmarkHasherF measures one call of F, which is one SHA-256 compression
// after the pk_seed midstate.
func BenchmarkHasherF(b *testing.B) {
	t := newHasher(&benchSeed)
	adrs := wotsCHashAddr(3, 7, 1, 2)
	x := benchSeed

	b.ReportAllocs()
	for b.Loop() {
		x = t.f(&adrs, &x)
	}
	benchSink = x
}

// BenchmarkHasherH2 measures one call of H on two child nodes.
func BenchmarkHasherH2(b *testing.B) {
	t := newHasher(&benchSeed)
	adrs := fxmssTreeAddr(3, 7)
	x, y := benchSeed, benchSeed

	b.ReportAllocs()
	for b.Loop() {
		x = t.h2(&adrs, &x, &y)
	}
	benchSink = x
}

// BenchmarkHasherPRF measures one call of the PRF.
func BenchmarkHasherPRF(b *testing.B) {
	t := newHasher(&benchSeed)
	adrs := wotsCPRFAddr(3, 7, Structure{Shape: ShapeBalanced, Depth: 2}, 1)
	x := benchSeed

	b.ReportAllocs()
	for b.Loop() {
		x = t.prf(&adrs, &x)
	}
	benchSink = x
}

// BenchmarkHasherChain15 measures a full 15-step WOTS chain, the unit of
// work that dominates key generation and signing.
func BenchmarkHasherChain15(b *testing.B) {
	t := newHasher(&benchSeed)
	x := benchSeed

	b.ReportAllocs()
	for b.Loop() {
		x = t.wotsTWChain(x, 0, 15, 2, 5, 9, 11)
	}
	benchSink = x
}

// BenchmarkHasherTweakTips measures the WOTS-TW public key compression,
// the longest input the hasher absorbs.
func BenchmarkHasherTweakTips(b *testing.B) {
	t := newHasher(&benchSeed)
	adrs := wotsTWPKAddr(2, 5, 9)
	var tips [wotsTWChainsSize]byte

	b.ReportAllocs()
	for b.Loop() {
		benchSink = t.tweak(&adrs, tips[:])
	}
}

// BenchmarkNewHasher measures the per-call setup cost of a hasher.
func BenchmarkNewHasher(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		t := newHasher(&benchSeed)
		benchSink[0] = t.buf[0]
	}
}

// benchMsg is a 32-byte message split into parts the way the signers pass
// it, with a context prefix, an empty context and a root.
var benchMsg = [][]byte{{0, 0}, nil, benchSeed[:], make([]byte, 32)}

// benchDigest keeps the compiler from discarding message digests.
var benchDigest [32]byte

// BenchmarkHMsgSL measures H_msg_sl, which runs once per stateless
// signature and verification.
func BenchmarkHMsgSL(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchDigest = hMsgSL(
			&benchSeed, &benchSeed, &benchSeed, benchMsg,
		)
	}
}

// BenchmarkHMsgSF measures H_msg_sf, which runs once per stateful
// signature and verification.
func BenchmarkHMsgSF(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchDigest = hMsgSF(
			&benchSeed, &benchSeed, &benchSeed, 3, 7, benchMsg,
		)
	}
}

// BenchmarkPRFMsgSL measures PRF_msg_sl, which runs once per stateless
// signature.
func BenchmarkPRFMsgSL(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSink = prfMsgSL(&benchSeed, &benchSeed, benchMsg)
	}
}

// BenchmarkPRFMsgSF measures PRF_msg_sf, which runs once per stateful
// signature.
func BenchmarkPRFMsgSF(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSink = prfMsgSF(&benchSeed, &benchSeed, 3, 7, benchMsg)
	}
}

// BenchmarkCompress measures one call of compress on every lane, with each
// output fed back into its lane as a WOTS chain does.
func BenchmarkCompress(b *testing.B) {
	t := newHasher(&benchSeed)
	for i := range laneCount {
		t.lanes.set(i, uint16(i), 0, &benchSeed, nil)
	}

	b.ReportAllocs()
	for b.Loop() {
		t.compress(laneCount)
		for i := range laneCount {
			copy(t.lanes.tail[i][laneMsg:], t.lanes.out[i][:])
		}
	}
	b.ReportMetric(
		float64(b.Elapsed().Nanoseconds())/float64(b.N*laneCount),
		"ns/compression",
	)
}

// BenchmarkHasherChains measures the 35 full chains of a WOTS-TW key.
func BenchmarkHasherChains(b *testing.B) {
	t := newHasher(&benchSeed)
	adrs := wotsTWHashAddr(2, 5, 9, 0, 0)
	var x [wotsTWChainsSize]byte

	b.ReportAllocs()
	for b.Loop() {
		t.chains(&adrs, x[:], chainStarts[:], chainEnds[:])
	}
	b.ReportMetric(
		float64(b.Elapsed().Nanoseconds())/
			float64(b.N*wotsTWChainCount*15),
		"ns/compression",
	)
}
