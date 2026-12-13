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
// # Tree layouts
//
// The stateful half of a key is a Merkle tree of one-time WOTS+C keys, and
// the signer chooses where its leaves sit. A leaf near the root gives a
// small signature and a deep leaf a large one, 16 bytes for each level. The
// verifier never learns the layout: it recomputes the root from one leaf,
// its position and its authentication path.
//
// A layout is a Tree, and a Tree can only be built by three constructors.
// Unbalanced and Balanced return the two layouts the specification
// prescribes. Join puts two layouts under one root, which is how a signer
// gets a layout of its own, for example a large balanced tree for routine
// signatures beside a short unbalanced chain whose few signatures are
// smaller. Each constructor returns a layout that can be signed for or
// fails, so GenerateKey has no layout to reject.
//
// The specification prescribes only the two shapes and asks for more study
// of others before they are used in production. A key with a joined layout
// is this package's extension on the signing side: its public key and its
// signatures are ordinary, but its serialized secret key is not the
// specification's (see ShapeCustom), and its one-time keys are derived from
// a seed that depends on the whole layout.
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
// of each balanced part of its layout and the bottom subtree of 1,024 leaves
// that holds the leaf in use, and every node outside a balanced part. A
// signature then computes no tree nodes, except that the first signature in
// each bottom subtree of a balanced part rebuilds that subtree. The cache holds
// public nodes only and does not change any signature.
//
// # Side channels
//
// The code does not attempt to be constant time, and it does not erase
// secret material from memory.
package shrincs
