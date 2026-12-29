// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build amd64 && !purego

package curve

import (
	"math/rand"
	"testing"
)

// TestFieldNoADX ensures that the assembly hands over to the Go code on a CPU
// that lacks the instructions.
func TestFieldNoADX(t *testing.T) {
	if !hasADX {
		t.Skip("the other tests cover this")
	}
	hasADX = false
	defer func() { hasADX = true }()

	rng := rand.New(rand.NewSource(11))
	for range 10000 {
		a, b := randFe(rng), randFe(rng)
		var x, y fe
		feMul(&x, &a, &b)
		y.mul(&a, &b)
		if x != y {
			t.Fatalf("mul %x * %x: want %x, got %x", a.n, b.n, x.n,
				y.n)
		}
		feMul(&x, &a, &a)
		y.sqr(&a)
		if x != y {
			t.Fatalf("sqr %x: want %x, got %x", a.n, x.n, y.n)
		}
	}
}
