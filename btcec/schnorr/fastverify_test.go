package schnorr

import (
	"bytes"
	"math/rand"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// refBIP340 is a BIP-340 verifier built on dcrd's arithmetic alone. Unlike
// schnorrVerify it does not parse the key through btcec.ParsePubKey, which
// uses internal/curve, so it is independent of the code under test.
func refBIP340(sig *Signature, msg []byte, px []byte) bool {
	if len(msg) != 32 || len(px) != 32 {
		return false
	}
	pub, err := secp.ParsePubKey(append([]byte{2}, px...))
	if err != nil {
		return false
	}
	var rb [32]byte
	sig.r.PutBytesUnchecked(rb[:])
	h := chainhash.TaggedHash(chainhash.TagBIP0340Challenge, rb[:], px, msg)
	var e secp.ModNScalar
	e.SetBytes((*[32]byte)(h))
	e.Negate()
	var P, R, sG, eP secp.JacobianPoint
	pub.AsJacobian(&P)
	secp.ScalarBaseMultNonConst(&sig.s, &sG)
	secp.ScalarMultNonConst(&e, &P, &eP)
	secp.AddNonConst(&sG, &eP, &R)
	if (R.X.IsZero() && R.Y.IsZero()) || R.Z.IsZero() {
		return false
	}
	R.ToAffine()
	if R.Y.IsOdd() {
		return false
	}
	return sig.r.Equals(&R.X)
}

// TestFastVerifyMatchesReference checks that the fast verifier accepts
// exactly what an independent BIP-340 check accepts, on valid and tampered
// signatures, and that schnorrVerify and the public Verify agree with it.
func TestFastVerifyMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(8))
	iters := 2000
	if testing.Short() {
		iters = 200
	}
	for i := 0; i < iters; i++ {
		var kb [32]byte
		rng.Read(kb[:])
		key, _ := btcec.PrivKeyFromBytes(kb[:])
		var hash [32]byte
		rng.Read(hash[:])
		sig, err := Sign(key, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		pub := key.PubKey()

		check := func(what string, s *Signature, h []byte,
			p *btcec.PublicKey) {

			t.Helper()
			want := refBIP340(s, h, SerializePubKey(p))
			if old := schnorrVerify(s, h, SerializePubKey(p)) == nil; old != want {
				t.Fatalf("%s: schnorrVerify = %v, reference %v",
					what, old, want)
			}
			if got := fastVerify(s, h, p); got != want {
				t.Fatalf("%s: fastVerify = %v, reference %v", what,
					got, want)
			}
			if got := s.Verify(h, p); got != want {
				t.Fatalf("%s: Verify = %v, reference %v", what, got,
					want)
			}
		}
		check("valid", sig, hash[:], pub)

		other, _ := btcec.NewPrivateKey()
		check("wrong key", sig, hash[:], other.PubKey())

		h2 := bytes.Clone(hash[:])
		h2[rng.Intn(32)] ^= 1 << uint(rng.Intn(8))
		check("wrong hash", sig, h2, pub)
		check("short hash", sig, hash[:31], pub)

		raw := sig.Serialize()
		raw[rng.Intn(64)] ^= 1 << uint(rng.Intn(8))
		if ts, err := ParseSignature(raw); err == nil {
			check("tampered", ts, hash[:], pub)
		}

		// A signature whose R has odd y: negate s and the nonce point
		// cannot be done without the key, so flip to R' = -R by using
		// the same r with the challenge of the negated key instead.
		var negPub btcec.JacobianPoint
		pub.AsJacobian(&negPub)
		negPub.Y.Negate(1).Normalize()
		np := btcec.NewPublicKey(&negPub.X, &negPub.Y)
		check("negated key", sig, hash[:], np)
	}
}

func BenchmarkFastSigVerify(b *testing.B) {
	key, _ := btcec.NewPrivateKey()
	hash := make([]byte, 32)
	rand.Read(hash)
	sig, _ := Sign(key, hash)
	pub := key.PubKey()
	sig.Verify(hash, pub)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !sig.Verify(hash, pub) {
			b.Fatal("invalid")
		}
	}
}

// TestBIP340VectorsFastPaths runs the BIP-340 test vectors through the fast
// verifier, Verify and the batch verifier.
func TestBIP340VectorsFastPaths(t *testing.T) {
	rng := rand.New(rand.NewSource(17))
	filler := makeBatch(t, rng, 9)
	var valid []BatchItem
	for i, test := range bip340TestVectors {
		pub, err := ParsePubKey(decodeHex(test.publicKey))
		if err != nil {
			continue
		}
		sig, err := ParseSignature(decodeHex(test.signature))
		if err != nil {
			continue
		}
		msg := decodeHex(test.message)
		if len(msg) != 32 {
			continue
		}
		if got := fastVerify(sig, msg, pub); got != test.verifyResult {
			t.Fatalf("vector %d: fastVerify = %v, want %v", i, got,
				test.verifyResult)
		}
		if got := sig.Verify(msg, pub); got != test.verifyResult {
			t.Fatalf("vector %d: Verify = %v, want %v", i, got,
				test.verifyResult)
		}
		item := BatchItem{Sig: sig, Hash: msg, PubKey: pub}
		batch := append(append([]BatchItem{}, filler...), item)
		if got := BatchVerify(batch); got != test.verifyResult {
			t.Fatalf("vector %d: BatchVerify = %v, want %v", i, got,
				test.verifyResult)
		}
		if test.verifyResult {
			valid = append(valid, item)
		}
	}
	if !BatchVerify(append(valid, filler...)) {
		t.Fatal("batch of all valid vectors rejected")
	}
}

func FuzzFastVerify(f *testing.F) {
	rng := rand.New(rand.NewSource(18))
	for _, it := range makeBatch(f, rng, 4) {
		f.Add(it.Sig.Serialize(), it.Hash, SerializePubKey(it.PubKey))
	}
	f.Fuzz(func(t *testing.T, rawSig, msg, rawPub []byte) {
		sig, err := ParseSignature(rawSig)
		if err != nil {
			return
		}
		pub, err := ParsePubKey(rawPub)
		if err != nil {
			return
		}
		want := refBIP340(sig, msg, SerializePubKey(pub))
		if got := fastVerify(sig, msg, pub); got && !want {
			t.Fatalf("fast path accepted an invalid signature")
		} else if !got && want && len(msg) == 32 {
			t.Fatalf("fast path rejected a valid signature")
		}
	})
}

// TestBatchOffCurveKey checks that a key built with NewPublicKey from a valid
// x and an inconsistent y is treated by BatchVerify as Verify treats it:
// lifted from x alone.
func TestBatchOffCurveKey(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	items := make([]BatchItem, 2*minBatch)
	for i := range items {
		var kb [32]byte
		rng.Read(kb[:])
		key, _ := btcec.PrivKeyFromBytes(kb[:])
		h := make([]byte, 32)
		rng.Read(h)
		sig, err := Sign(key, h)
		if err != nil {
			t.Fatal(err)
		}
		items[i] = BatchItem{Sig: sig, Hash: h, PubKey: key.PubKey()}
	}
	var j btcec.JacobianPoint
	items[0].PubKey.AsJacobian(&j)
	var one btcec.FieldVal
	one.SetInt(1)
	j.Y.Add(&one).Normalize()
	items[0].PubKey = btcec.NewPublicKey(&j.X, &j.Y)
	if items[0].PubKey.IsOnCurve() {
		t.Fatal("test key is on the curve")
	}

	if !items[0].Sig.Verify(items[0].Hash, items[0].PubKey) {
		t.Fatal("Verify rejects the off-curve key")
	}
	if !fastVerify(items[0].Sig, items[0].Hash, items[0].PubKey) {
		t.Fatal("fastVerify rejects the off-curve key")
	}
	for _, n := range []int{minBatch - 1, minBatch, len(items)} {
		if !BatchVerify(items[:n]) {
			t.Fatalf("BatchVerify of %d items disagrees with Verify", n)
		}
	}
}
