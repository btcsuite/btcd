package curve

import (
	"math/big"
	"math/rand"
	"testing"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

func randScalar(rng *rand.Rand) Scalar {
	var b [32]byte
	switch rng.Intn(8) {
	case 0: // small
		b[31] = byte(rng.Intn(4))
	case 1: // near n
		nb := nBig.Bytes()
		copy(b[:], nb)
		b[31] -= byte(rng.Intn(4))
	case 2: // 128-bit
		rng.Read(b[16:])
	default:
		rng.Read(b[:])
	}
	var s Scalar
	s.SetBytes(&b)
	return s
}

func geFromSecp(p *secp.JacobianPoint) ge {
	q := *p
	q.ToAffine()
	var xb, yb [32]byte
	q.X.PutBytes(&xb)
	q.Y.PutBytes(&yb)
	var g ge
	g.x.setB32(&xb)
	g.y.setB32(&yb)
	return g
}

func refMul(a *secp.JacobianPoint, na, ng *Scalar) secp.JacobianPoint {
	var x, y, r secp.JacobianPoint
	secp.ScalarMultNonConst(na, a, &x)
	secp.ScalarBaseMultNonConst(ng, &y)
	secp.AddNonConst(&x, &y, &r)
	r.ToAffine()
	return r
}

func samePoint(t *testing.T, got *gej, want *secp.JacobianPoint) {
	t.Helper()
	wantInf := (want.X.IsZero() && want.Y.IsZero()) || want.Z.IsZero()
	if got.infinity || wantInf {
		if got.infinity != wantInf {
			t.Fatalf("infinity mismatch: got %v want %v", got.infinity,
				wantInf)
		}
		return
	}
	g := got.toSecp()
	if !g.X.Equals(&want.X) || !g.Y.Equals(&want.Y) {
		t.Fatalf("point mismatch")
	}
}

func TestEcmultMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	iters := 3000
	if testing.Short() {
		iters = 300
	}
	for i := 0; i < iters; i++ {
		k := randScalar(rng)
		var a secp.JacobianPoint
		secp.ScalarBaseMultNonConst(&k, &a)
		if k.IsZero() {
			continue
		}
		na, ng := randScalar(rng), randScalar(rng)
		if i%10 == 0 {
			// na*a + ng*G = 0 when ng = -na*k.
			ng.Mul2(&na, &k).Negate()
		}
		if i%10 == 1 {
			// na*a = ng*G: doubling inside the accumulation.
			ng.Mul2(&na, &k)
		}
		ag := geFromSecp(&a)
		var r gej
		if !ecmult(&r, &ag, &na, &ng) {
			t.Fatalf("ecmult fell back")
		}
		want := refMul(&a, &na, &ng)
		samePoint(t, &r, &want)
	}
}

func TestGLVConstants(t *testing.T) {
	big1 := big.NewInt(1)
	lam := mustBig("5363ad4cc05c30e0a5261c028812645a122e22ea20816678df02967c1b23bd72")
	bet := mustBig("7ae96a2b657c07106e64479eac3434e99cf0497512f58995c1396c28719501ee")
	if new(big.Int).Exp(lam, big.NewInt(3), nBig).Cmp(big1) != 0 ||
		lam.Cmp(big1) == 0 {
		t.Fatal("lambda is not a cube root of unity mod n")
	}
	if new(big.Int).Exp(bet, big.NewInt(3), pBig).Cmp(big1) != 0 {
		t.Fatal("beta is not a cube root of unity mod p")
	}
	if feBig(&beta).Cmp(bet) != 0 {
		t.Fatal("beta limbs")
	}
	l := limbs(&lambda)
	if limbsBig(l).Cmp(lam) != 0 {
		t.Fatal("lambda limbs")
	}
	// lambda*G = (beta*Gx, Gy) ties lambda to beta.
	var lg secp.JacobianPoint
	secp.ScalarBaseMultNonConst(&lambda, &lg)
	lga := geFromSecp(&lg)
	var bx fe
	bx.mul(&gen.x, &beta).normalize()
	if !bx.equal(&lga.x) || !lga.y.equal(&gen.y) {
		t.Fatal("lambda*G != (beta*x, y)")
	}

	// The lattice basis: a1 + b1*lambda = a2 + b2*lambda = 0 mod n.
	a1 := mustBig("3086d221a7d46bcde86c90e49284eb15")
	b1 := new(big.Int).Neg(mustBig("e4437ed6010e88286f547fa90abfe4c3"))
	a2 := mustBig("114ca50f7a8e2f3f657c1108d9d44cfd8")
	b2 := mustBig("3086d221a7d46bcde86c90e49284eb15")
	for _, v := range [][2]*big.Int{{a1, b1}, {a2, b2}} {
		s := new(big.Int).Mul(v[1], lam)
		s.Add(s, v[0]).Mod(s, nBig)
		if s.Sign() != 0 {
			t.Fatal("lattice vector")
		}
	}
	if d := new(big.Int).Sub(new(big.Int).Mul(a1, b2),
		new(big.Int).Mul(a2, b1)); d.Cmp(nBig) != 0 {
		t.Fatal("lattice determinant")
	}
	mb1 := limbs(&minusB1)
	mb2 := limbs(&minusB2)
	if limbsBig(mb1).Cmp(new(big.Int).Neg(b1)) != 0 ||
		limbsBig(mb2).Cmp(new(big.Int).Sub(nBig, b2)) != 0 {
		t.Fatal("minus b constants")
	}
	// g1 = round(2^384*b2/n), g2 = round(2^384*(-b1)/n).
	roundDiv := func(x *big.Int) *big.Int {
		num := new(big.Int).Lsh(x, 384)
		num.Add(num, new(big.Int).Rsh(nBig, 1))
		return num.Div(num, nBig)
	}
	if limbsBig(g1).Cmp(roundDiv(b2)) != 0 ||
		limbsBig(g2).Cmp(roundDiv(new(big.Int).Neg(b1))) != 0 {
		t.Fatal("g constants")
	}
}

func limbsBig(l [4]uint64) *big.Int {
	v := new(big.Int)
	for i := 3; i >= 0; i-- {
		v.Lsh(v, 64)
		v.Add(v, new(big.Int).SetUint64(l[i]))
	}
	return v
}

func TestSplitAndWnaf(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	for i := 0; i < 100000; i++ {
		k := randScalar(rng)
		r1, r2 := splitLambda(&k)
		var chk Scalar
		chk.Mul2(&r2, &lambda).Add(&r1)
		if !chk.Equals(&k) {
			t.Fatal("split identity")
		}
		for _, s := range []Scalar{r1, r2} {
			for _, w := range []uint{windowA, windowG} {
				var out [wnafLen]int32
				n, ok := wnaf(&out, s, w)
				if !ok {
					t.Fatalf("split half too large: %v", s)
				}
				// Recompose and compare.
				v := new(big.Int)
				for j := n - 1; j >= 0; j-- {
					v.Lsh(v, 1)
					d := out[j]
					if d != 0 && (d%2 == 0 || d >= 1<<(w-1) ||
						d <= -(1<<(w-1))) {
						t.Fatalf("bad digit %d", d)
					}
					v.Add(v, big.NewInt(int64(d)))
				}
				v.Mod(v, nBig)
				sb := s.Bytes()
				if v.Cmp(new(big.Int).SetBytes(sb[:])) != 0 {
					t.Fatalf("wnaf recomposition")
				}
			}
		}
	}
}

func BenchmarkEcmult(b *testing.B) {
	rng := rand.New(rand.NewSource(6))
	k := randScalar(rng)
	var a secp.JacobianPoint
	secp.ScalarBaseMultNonConst(&k, &a)
	ag := geFromSecp(&a)
	var na, ng Scalar
	na.SetByteSlice([]byte{0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78,
		0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56,
		0x78, 0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78, 0x12, 0x34,
		0x56, 0x78})
	ng.Mul2(&na, &na)
	gTables()
	b.ResetTimer()
	var r gej
	for i := 0; i < b.N; i++ {
		ecmult(&r, &ag, &na, &ng)
	}
}

func BenchmarkGTables(b *testing.B) {
	for i := 0; i < b.N; i++ {
		var g gej
		g.setGE(&gen)
		oddMultiples(&gen, tableSizeG)
	}
}

func TestOrderConstants(t *testing.T) {
	if feBig(&orderAsFe).Cmp(nBig) != 0 {
		t.Fatal("orderAsFe")
	}
	if new(big.Int).SetBytes(pMinusN[:]).Cmp(new(big.Int).Sub(pBig, nBig)) != 0 {
		t.Fatal("pMinusN")
	}
}
