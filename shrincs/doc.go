// Package shrincs implements SHRINCS, a hash-based signature scheme that
// pairs a stateful FXMSS signer, whose signatures are small, with a
// stateless SLH-DSA signer that stays usable if the signer's state is lost.
//
// A public key commits to both halves, and every signature binds the root of
// the other half, so a signature from either path verifies under the same
// 48-byte public key. The first byte of a signature tells the verifier which
// path made it.
//
// The implementation follows the SHRINCS draft specification and its Python
// reference implementation at https://github.com/SHRINCS/shrincs-bip, and is
// checked against the test vectors generated from that reference. The draft
// is experimental and may change incompatibly.
//
// # State
//
// The stateful path signs with one-time WOTS+C keys selected by a state
// counter that the caller supplies through WithStateCounter. Signing two
// different messages with the same counter reveals enough of the one-time
// key to forge signatures. This package keeps no state: the caller must
// store the counter durably, increment it before releasing each stateful
// signature, never restore it from a backup, and never sign concurrently
// with one key. When the counter cannot be trusted, sign without
// WithStateCounter to use the stateless path.
//
// # Signing cost
//
// By default a stateful signature recomputes the whole FXMSS tree to build
// its authentication path, so with a balanced tree of depth d it costs as
// much as key generation, 2^d one-time key generations. A key generated with
// WithNodeCache, or given a cache later with BuildNodeCache, keeps the top
// of the tree and the bottom subtree of 1,024 leaves that holds the leaf in
// use. A signature then computes no tree nodes, except that the first
// signature in each bottom subtree rebuilds that subtree. The cache holds
// public nodes only and does not change any signature.
//
// # Side channels
//
// The code does not attempt to be constant time, and it does not erase
// secret material from memory.
package shrincs
