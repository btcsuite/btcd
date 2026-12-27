// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build !amd64 || purego

package curve

// hasADX is false where there is no assembly.
const hasADX = false

// mul sets r = a*b mod p. r may alias a or b.
func (r *fe) mul(a, b *fe) *fe {
	feMul(r, a, b)
	return r
}

// sqr sets r = a^2 mod p. r may alias a.
func (r *fe) sqr(a *fe) *fe {
	feSqr(r, a)
	return r
}
