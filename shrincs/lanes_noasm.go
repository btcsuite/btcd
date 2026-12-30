//go:build !(amd64 || arm64) || purego

package shrincs

// haveCompress4 is false, since this build has no multi-lane SHA-256.
const haveCompress4 = false

// compress4 is never called in this build.
func compress4(*[8]uint32, *lanes) {
	panic("shrincs: no multi-lane SHA-256")
}
