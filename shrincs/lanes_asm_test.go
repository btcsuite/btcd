//go:build (amd64 || arm64) && !purego

package shrincs

import "testing"

// eachCompress runs f with the assembly and again with the standard library
// behind compress. It changes a package variable, so a test that uses it must
// not be parallel: the tests that call t.Parallel only resume once the ones
// that do not have returned.
func eachCompress(t *testing.T, f func(t *testing.T)) {
	if haveCompress4 {
		t.Run("asm", f)

		haveCompress4 = false
		defer func() { haveCompress4 = true }()
	}
	t.Run("stdlib", f)
}
