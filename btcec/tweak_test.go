// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcec

import (
	"math/rand"
	"testing"
)

// TestTweakAddPubKey compares TweakAddPubKey with the reference arithmetic,
// including a tweak that cancels the key.
func TestTweakAddPubKey(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 500; i++ {
		var kb, tb [32]byte
		rng.Read(kb[:])
		rng.Read(tb[:])
		priv, _ := PrivKeyFromBytes(kb[:])
		var tweak ModNScalar
		tweak.SetBytes(&tb)
		if i == 0 {
			tweak.NegateVal(&priv.Key)
		}

		var pj, kg, want JacobianPoint
		priv.PubKey().AsJacobian(&pj)
		ScalarBaseMultNonConst(&tweak, &kg)
		AddNonConst(&pj, &kg, &want)
		inf := (want.X.IsZero() && want.Y.IsZero()) || want.Z.IsZero()

		got, ok := TweakAddPubKey(priv.PubKey(), &tweak)
		if ok == inf {
			t.Fatalf("case %d: ok=%v, reference infinity=%v", i, ok,
				inf)
		}
		if !ok {
			continue
		}
		want.ToAffine()
		if !got.IsEqual(NewPublicKey(&want.X, &want.Y)) {
			t.Fatalf("case %d: mismatch", i)
		}
	}
}
