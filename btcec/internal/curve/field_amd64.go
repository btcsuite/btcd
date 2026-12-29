// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build amd64 && !purego

package curve

// feMulADX and feSqrADX go on in feMul and feSqr if hasADX is false. The assembly
// decides that, so that mul and sqr are small enough to be inlined.
//
//go:noescape
func feMulADX(r, a, b *fe)

//go:noescape
func feSqrADX(r, a *fe)

func cpuid(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)

// hasADX reports BMI2 (MULX) and ADX (ADCX/ADOX) support:
// CPUID.(EAX=7,ECX=0):EBX bits 8 and 19.
var hasADX = func() bool {
	maxID, _, _, _ := cpuid(0, 0)
	if maxID < 7 {
		return false
	}
	_, ebx, _, _ := cpuid(7, 0)
	return ebx&(1<<8) != 0 && ebx&(1<<19) != 0
}()

// mul sets r = a*b mod p. r may alias a or b.
func (r *fe) mul(a, b *fe) *fe {
	feMulADX(r, a, b)
	return r
}

// sqr sets r = a^2 mod p. r may alias a.
func (r *fe) sqr(a *fe) *fe {
	feSqrADX(r, a)
	return r
}
