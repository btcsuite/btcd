// Package shrincs implements SHRINCS, a hash-based signature scheme that
// pairs a stateful FXMSS signer, whose signatures are small, with a
// stateless SLH-DSA signer that stays usable if the signer's state is lost.
//
// A public key commits to both halves, and every signature binds the root of
// the other half, so a signature from either path verifies under the same
// 48-byte public key. The first byte of a signature tells the verifier which
// path made it.
//
// The implementation follows the [BIP 363 draft] and its Python reference.
// Stateful signatures encode a leaf index in at most four bytes. Hash
// inputs still use eight bytes for the index, and the state counter is
// still a uint64. The draft is experimental and may change incompatibly.
//
// The reference rejects depth-zero keys. This package accepts them as
// an extension for stateless signing.
//
// # Tree layouts
//
// The stateful half of a key is a Merkle tree of one-time WOTS+C keys, and
// the signer chooses where its leaves sit. A leaf near the root gives a
// small signature and a deep leaf a large one, 16 bytes for each level. The
// verifier never learns the layout: it recomputes the root from one leaf,
// its position and its authentication path.
//
// A layout is a Tree, and a Tree can only be built by its constructors.
// Unbalanced and Balanced return the two layouts the specification
// prescribes. Join puts two layouts under one root, which is how a signer
// gets a layout of its own, for example a large balanced tree for routine
// signatures beside a short unbalanced chain whose few signatures are
// smaller. Each constructor returns a layout that can be signed for or
// fails, so GenerateKey has no layout to reject.
//
// A layout is a prefix code over its leaves, so a signer that can weigh its
// state counters can ask for the layout with the smallest expected
// signature. Huffman takes one weight per counter and returns that layout,
// built with Join and Balanced and no deeper than 32 levels.
//
// The specification prescribes only the two shapes and asks for more study
// of others before they are used in production. A key with a joined layout
// is this package's extension on the signing side: its public key and its
// signatures are ordinary, but its serialized secret key is not the
// specification's (see ShapeCustom), and its one-time keys are derived from
// a seed that depends on the whole layout.
//
// # Keys with one path
//
// Each path checks its signature against its own root and only hashes the
// other root into the message, so a key can have one path disabled by
// setting that path's root to sixteen zero bytes. GenerateStatefulKey and
// GenerateStatelessKey build such keys, and Sign refuses to sign on a
// disabled path. PublicKey.Mode reads the roots, so a third party can
// confirm from the public key alone that a path is disabled. Signing on
// that path would take an authentication path that hashes to zero, a
// preimage search of about 2^128 tries even for the key's own maker; this
// is argued from the hash, not proven.
//
// A key with one path is this package's extension. Its public key and
// signatures are ordinary, so a verifier that follows the specification
// accepts them. Its secret key has the specification's form, but a signer
// that does not know about modes would sign on the disabled path, and
// those signatures would not verify. Its sk_seed is derived from the seed
// with a tag for its mode, so it shares no secret tree with a key of
// another mode made from the same seed.
//
// # State
//
// The stateful path signs with one-time WOTS+C keys selected by a state
// counter that the caller supplies through WithStateCounter. Signing two
// different (msg, ctx) pairs with the same counter, even pairs that differ
// only in ctx, reveals enough of the one-time key to forge signatures.
// This package keeps no state. The caller must follow the "On Managing
// State" section of the specification: keep the counter in rollback
// resistant storage protected against unauthorized modification, increment
// it before releasing each stateful signature, never restore it from a
// backup, never export it to or import it from other software, and never
// sign concurrently with one key. When the counter cannot be trusted, sign
// without WithStateCounter to use the stateless path.
//
// The stateless path uses a non-standard SLH-DSA parameter set with a
// budget of 2^40 signatures per key, so a key that falls back to it stays
// usable up to that many stateless signatures.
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
//
// [BIP 363 draft]: https://github.com/SHRINCS/bips/tree/19e39029f73ff8a1b096ec67798d8d9675955406/bip-0363
package shrincs
