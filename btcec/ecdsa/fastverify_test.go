package ecdsa

import (
	"bytes"
	"math/big"
	"math/rand"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
)

// TestVerifyMatchesReference checks that Verify gives the same answer as
// dcrd's Signature.Verify on valid signatures, tampered signatures, wrong
// keys, wrong messages, and r values in the r+n < p range.
func TestVerifyMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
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
		sig := Sign(key, hash[:])
		pub := key.PubKey()

		check := func(what string, s *Signature, h []byte,
			p *btcec.PublicKey) {

			t.Helper()
			want := s.Verify(h, p)
			if got := Verify(s, h, p); got != want {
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

		r, s := sig.R(), sig.S()
		var one btcec.ModNScalar
		one.SetInt(1)
		r2 := r
		r2.Add(&one)
		check("tampered r", NewSignature(&r2, &s), hash[:], pub)
		s2 := s
		s2.Add(&one)
		check("tampered s", NewSignature(&r, &s2), hash[:], pub)
		var sn btcec.ModNScalar
		sn.NegateVal(&s)
		check("negated s", NewSignature(&r, &sn), hash[:], pub)

		// Short and long hashes go through SetByteSlice in both.
		check("short hash", sig, hash[:20], pub)
		long := append(bytes.Clone(hash[:]), 1, 2, 3)
		check("long hash", sig, long, pub)

		// Small r values exercise the r+n < p branch.
		var small btcec.ModNScalar
		small.SetInt(uint32(rng.Intn(1000) + 1))
		check("small r", NewSignature(&small, &s), hash[:], pub)
	}
}

func BenchmarkFastVerify(b *testing.B) {
	key, _ := btcec.NewPrivateKey()
	hash := make([]byte, 32)
	rand.Read(hash)
	sig := Sign(key, hash)
	pub := key.PubKey()
	Verify(sig, hash, pub)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !Verify(sig, hash, pub) {
			b.Fatal("invalid")
		}
	}
}

func BenchmarkRefVerify(b *testing.B) {
	key, _ := btcec.NewPrivateKey()
	hash := make([]byte, 32)
	rand.Read(hash)
	sig := Sign(key, hash)
	pub := key.PubKey()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !sig.Verify(hash, pub) {
			b.Fatal("invalid")
		}
	}
}

// TestVerifyRPlusN builds a valid signature whose nonce point has
// x >= n, so that r = x - n and only the r+n comparison matches.
func TestVerifyRPlusN(t *testing.T) {
	// x = n + 5 and up, until x^3 + 7 is a square.
	n := btcec.S256().N
	x := new(big.Int).Add(n, big.NewInt(5))
	p := btcec.S256().P
	var X btcec.JacobianPoint
	for {
		var xb [32]byte
		x.FillBytes(xb[:])
		X.X.SetBytes(&xb)
		if btcec.DecompressY(&X.X, false, &X.Y) {
			break
		}
		x.Add(x, big.NewInt(1))
	}
	if x.Cmp(p) >= 0 {
		t.Fatal("ran past p")
	}
	X.Z.SetInt(1)

	// Q = X - u1*G with u2 = 1, so u1*G + u2*Q = X.
	var u1 btcec.ModNScalar
	u1.SetInt(123456789)
	var u1G, Q btcec.JacobianPoint
	btcec.ScalarBaseMultNonConst(&u1, &u1G)
	u1G.Y.Negate(1).Normalize()
	btcec.AddNonConst(&X, &u1G, &Q)
	Q.ToAffine()
	pub := btcec.NewPublicKey(&Q.X, &Q.Y)

	// r = x - n; u2 = r/s = 1 gives s = r; u1 = e/s gives e = u1*r.
	var r btcec.ModNScalar
	r.SetByteSlice(new(big.Int).Sub(x, n).Bytes())
	s := r
	var e btcec.ModNScalar
	e.Mul2(&u1, &r)
	hash := e.Bytes()

	sig := NewSignature(&r, &s)
	if !sig.Verify(hash[:], pub) {
		t.Fatal("reference rejects the constructed signature")
	}
	if !Verify(sig, hash[:], pub) {
		t.Fatal("Verify rejects a valid r+n signature")
	}
	// And with a different hash it must fail in both.
	hash[0] ^= 1
	if sig.Verify(hash[:], pub) || Verify(sig, hash[:], pub) {
		t.Fatal("tampered hash accepted")
	}
}

func FuzzVerify(f *testing.F) {
	key, _ := btcec.PrivKeyFromBytes([]byte{1, 2, 3})
	hash := make([]byte, 32)
	sig := Sign(key, hash)
	f.Add(sig.Serialize(), hash, key.PubKey().SerializeCompressed())
	f.Fuzz(func(t *testing.T, rawSig, h, rawPub []byte) {
		s, err := ParseDERSignature(rawSig)
		if err != nil {
			return
		}
		pub, err := btcec.ParsePubKey(rawPub)
		if err != nil {
			return
		}
		if Verify(s, h, pub) != s.Verify(h, pub) {
			t.Fatalf("Verify disagrees with the reference")
		}
	})
}
