// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcec

import "github.com/btcsuite/btcd/btcec/v2/internal/curve"

// TweakAddPubKey returns pubKey + k*G, as used to derive taproot output keys.
// It reports false if the sum is the point at infinity.
//
// It runs in variable time and must only be used with public values.
func TweakAddPubKey(pubKey *PublicKey, k *ModNScalar) (*PublicKey, bool) {
	var pj JacobianPoint
	pubKey.AsJacobian(&pj)
	var px, py [32]byte
	pj.X.PutBytes(&px)
	pj.Y.PutBytes(&py)
	pt, ok := curve.PointFromXY(&px, &py)
	if ok {
		q, ok := curve.TweakAdd(&pt, k)
		if !ok {
			return nil, false
		}
		qx, qy := q.XY()
		var x, y FieldVal
		x.SetBytes(&qx)
		y.SetBytes(&qy)
		return NewPublicKey(&x, &y), true
	}

	// Not reachable for a valid key; use the reference arithmetic.
	var kg, sum JacobianPoint
	ScalarBaseMultNonConst(k, &kg)
	AddNonConst(&pj, &kg, &sum)
	if (sum.X.IsZero() && sum.Y.IsZero()) || sum.Z.IsZero() {
		return nil, false
	}
	sum.ToAffine()
	return NewPublicKey(&sum.X, &sum.Y), true
}
