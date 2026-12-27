// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// refTaprootOutputKey is ComputeTaprootOutputKey as it was before the fast
// path, on dcrd's arithmetic alone. A panic is returned as a string.
func refTaprootOutputKey(pubKey *btcec.PublicKey, root []byte) (out string) {
	defer func() {
		if p := recover(); p != nil {
			out = fmt.Sprint("panic: ", p)
		}
	}()
	ik, _ := secp.ParsePubKey(
		append([]byte{2}, pubKey.SerializeCompressed()[1:]...),
	)
	h := chainhash.TaggedHash(
		chainhash.TagTapTweak, ik.SerializeCompressed()[1:], root,
	)
	var s secp.ModNScalar
	s.SetBytes((*[32]byte)(h))
	var a, b, c secp.JacobianPoint
	ik.AsJacobian(&a)
	secp.ScalarBaseMultNonConst(&s, &b)
	secp.AddNonConst(&a, &b, &c)
	c.ToAffine()
	return fmt.Sprintf("%x", secp.NewPublicKey(&c.X, &c.Y).
		SerializeUncompressed())
}

func taprootOutputKeyString(pubKey *btcec.PublicKey, root []byte) (out string) {
	defer func() {
		if p := recover(); p != nil {
			out = fmt.Sprint("panic: ", p)
		}
	}()
	return fmt.Sprintf("%x", ComputeTaprootOutputKey(pubKey, root).
		SerializeUncompressed())
}

// TestComputeTaprootOutputKeyReference checks ComputeTaprootOutputKey against
// the reference for valid keys of both parities and for keys built with
// NewPublicKey that are not on the curve, including the ones the reference
// panics on.
func TestComputeTaprootOutputKeyReference(t *testing.T) {
	check := func(name string, pub *btcec.PublicKey, root []byte) {
		t.Helper()
		want := refTaprootOutputKey(pub, root)
		if got := taprootOutputKeyString(pub, root); got != want {
			t.Fatalf("%s: got %s, want %s", name, got, want)
		}
	}

	rng := rand.New(rand.NewSource(3))
	for i := 0; i < 2000; i++ {
		var kb [32]byte
		rng.Read(kb[:])
		key, _ := btcec.PrivKeyFromBytes(kb[:])
		root := make([]byte, 32*(i%2))
		rng.Read(root)
		check("random key", key.PubKey(), root)
	}

	mk := func(x, y uint16) *btcec.PublicKey {
		var a, b btcec.FieldVal
		a.SetInt(x)
		b.SetInt(y)
		return btcec.NewPublicKey(&a, &b)
	}
	check("valid x, wrong even y", mk(1, 2), nil)
	check("valid x, wrong odd y", mk(1, 3), nil)
	check("invalid x, even y", mk(5, 2), nil)
	check("invalid x, odd y", mk(5, 3), nil)
	check("zero point", mk(0, 0), nil)
}
