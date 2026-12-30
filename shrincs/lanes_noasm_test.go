//go:build !(amd64 || arm64) || purego

package shrincs

import "testing"

// eachCompress runs f with the only implementation this build has.
func eachCompress(t *testing.T, f func(t *testing.T)) {
	t.Run("stdlib", f)
}
