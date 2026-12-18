//go:build !purego

package shrincs

import "golang.org/x/sys/cpu"

// haveCompress4 reports whether this CPU has the SHA extensions (SHA-NI) and
// the SSE4.1 and SSSE3 instructions that compress4 uses. It is a variable so
// that the tests can turn them off.
var haveCompress4 = hasSHANI() && cpu.X86.HasSSE41 && cpu.X86.HasSSSE3

// hasSHANI reports whether CPUID leaf 7 lists the SHA extensions. The
// golang.org/x/sys/cpu package does not report them.
func hasSHANI() bool

// compress4 compresses the block of every lane of l, starting from state, and
// writes the first 16 bytes of each result to l.out. The lanes are compressed
// two at a time, which is as many as the 16 XMM registers hold, with their
// rounds interleaved, since the CPU can start a SHA-256 round instruction
// before the previous one of the same block has finished.
//
//go:noescape
func compress4(state *[8]uint32, l *lanes)
