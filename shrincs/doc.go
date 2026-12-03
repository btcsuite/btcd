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
// # Side channels
//
// The code does not attempt to be constant time, and it does not erase
// secret material from memory.
package shrincs
