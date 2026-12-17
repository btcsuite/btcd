//go:build !purego

package shrincs

import "golang.org/x/sys/cpu"

// haveCompress4 reports whether this CPU has the SHA-256 instructions that
// compress4 uses. It is a variable so that the tests can turn them off.
var haveCompress4 = cpu.ARM64.HasSHA2

// compress4 compresses the block of every lane of l, starting from state, and
// writes the first 16 bytes of each result to l.out. The four compressions
// are interleaved, since the CPU can start a SHA-256 round instruction well
// before the previous one of the same block has finished.
//
//go:noescape
func compress4(state *[8]uint32, l *lanes)
