package shrincs

import (
	"encoding/binary"
	"errors"
	"math"
)

var (
	// ErrInvalidStructure is returned for an FXMSS structure with an
	// unknown shape, or a balanced shape deeper than BXMSSMaxDepth.
	ErrInvalidStructure = errors.New("shrincs: invalid FXMSS structure")

	// ErrInvalidSeedSize is returned when GenerateKey is given a seed that
	// is not SeedSize bytes.
	ErrInvalidSeedSize = errors.New("shrincs: seed must be 48 bytes")

	// ErrInvalidKeySize is returned when a serialized key has the wrong
	// length.
	ErrInvalidKeySize = errors.New("shrincs: invalid key length")

	// ErrContextTooLong is returned when a context string exceeds
	// MaxContextSize bytes.
	ErrContextTooLong = errors.New("shrincs: context exceeds 255 bytes")
)

// Shape selects how WOTS+C leaves are laid out in the FXMSS tree.
type Shape uint8

const (
	// ShapeUnbalanced is UXMSS: a left-leaning tree of the given depth
	// whose right children are all leaves. It holds depth+1 stateful
	// signatures, the earliest of which are the smallest.
	ShapeUnbalanced Shape = 0

	// ShapeBalanced is BXMSS: a complete binary tree of the given depth.
	// It holds 2**depth stateful signatures, all of the same size.
	ShapeBalanced Shape = 1
)

// Structure is the shape and depth of a key's FXMSS tree, serialized as a
// shape byte followed by a depth byte.
//
// Generating a key or a stateful signature for a balanced tree of depth d
// costs on the order of 2**d WOTS+C key generations. Depths are permitted
// up to BXMSSMaxDepth, so a structure taken from an untrusted source must be
// bounded by the caller before use.
type Structure struct {
	Shape Shape
	Depth uint8
}

// validate reports whether the structure is one the specification defines.
func (s Structure) validate() error {
	switch s.Shape {
	case ShapeUnbalanced:
		return nil

	case ShapeBalanced:
		if s.Depth > BXMSSMaxDepth {
			return ErrInvalidStructure
		}
		return nil

	default:
		return ErrInvalidStructure
	}
}

// balanced reports whether the tree is BXMSS.
func (s Structure) balanced() bool {
	return s.Shape == ShapeBalanced
}

// MaxStateCounter returns the last state counter that selects a stateful
// leaf, and false if the structure has no stateful leaves (depth zero). A
// signer must durably record exhaustion before signing with this counter.
func (s Structure) MaxStateCounter() (uint64, bool) {
	switch {
	case s.Depth == 0:
		return 0, false

	case !s.balanced():
		return uint64(s.Depth), true

	case s.Depth >= fxmssIndexBits:
		return math.MaxUint64, true

	default:
		return 1<<s.Depth - 1, true
	}
}

// leafSelect returns the (index, height) of the WOTS+C leaf that state
// counter ctr selects, and false when ctr selects no leaf, in which case the
// signer falls back to the stateless path. The structure must be valid.
func (s Structure) leafSelect(ctr uint64) (uint64, uint8, bool) {
	last, ok := s.MaxStateCounter()
	if !ok || ctr > last {
		return 0, 0, false
	}

	if s.balanced() {
		return ctr, FXMSSHeight - s.Depth, true
	}

	// The unbalanced tree hands out its right-hand leaves from the root
	// downwards, and finally the bottom-left leaf.
	if ctr == uint64(s.Depth) {
		return 0, FXMSSHeight - s.Depth, true
	}

	return 1, FXMSSHeight - 1 - uint8(ctr), true
}

// PublicKey is a SHRINCS public key: pk_seed, the stateless root and the
// stateful root.
type PublicKey struct {
	pkSeed node
	slRoot node
	sfRoot node
}

// ParsePublicKey parses a 48-byte serialized public key.
func ParsePublicKey(b []byte) (*PublicKey, error) {
	if len(b) != PublicKeySize {
		return nil, ErrInvalidKeySize
	}

	var pk PublicKey
	copy(pk.pkSeed[:], b[0:16])
	copy(pk.slRoot[:], b[16:32])
	copy(pk.sfRoot[:], b[32:48])

	return &pk, nil
}

// Serialize returns the 48-byte encoding pk_seed || sl_root || sf_root.
func (pk *PublicKey) Serialize() []byte {
	b := make([]byte, 0, PublicKeySize)
	b = append(b, pk.pkSeed[:]...)
	b = append(b, pk.slRoot[:]...)

	return append(b, pk.sfRoot[:]...)
}

// PrivateKey is a SHRINCS secret key. It holds no state counter: the caller
// owns the counter and must follow the state-management rules of the
// specification, which forbid ever signing two different messages with the
// same counter.
type PrivateKey struct {
	skSeed    node
	skPRF     node
	pub       PublicKey
	structure Structure

	// cache, if set, holds the FXMSS nodes stateful signing reads its
	// authentication paths from. It is never serialized.
	cache *nodeCache
}

// GenerateKey derives a key pair from a 48-byte seed, which must come from a
// cryptographically secure random source, and an FXMSS structure.
func GenerateKey(seed []byte, s Structure, opts ...KeyOption) (*PrivateKey,
	error) {

	var o keyOptions
	for _, opt := range opts {
		opt(&o)
	}

	if len(seed) != SeedSize {
		return nil, ErrInvalidSeedSize
	}
	if err := s.validate(); err != nil {
		return nil, err
	}

	sk := PrivateKey{structure: s}
	copy(sk.skSeed[:], seed[0:16])
	copy(sk.skPRF[:], seed[16:32])
	copy(sk.pub.pkSeed[:], seed[32:48])

	t := newHasher(&sk.pub.pkSeed)
	sk.pub.slRoot = t.xmssNode(
		&sk.skSeed, 0, sphxXMSSHeight, sphxLayerCount-1, 0,
	)

	// Building the node cache computes the stateful root on the way, so
	// a cached key never computes the tree twice.
	if o.nodeCache && s.cacheable() {
		c, err := newNodeCache(
			&sk.pub.pkSeed, &sk.skSeed, s, cacheBottomLevels,
		)
		if err != nil {
			return nil, err
		}
		sk.pub.sfRoot = c.root()
		sk.cache = c

		return &sk, nil
	}

	sk.pub.sfRoot = t.fxmssNode(&sk.skSeed, 0, FXMSSHeight, s)

	return &sk, nil
}

// ParsePrivateKey parses an 82-byte serialized secret key, rejecting one
// whose FXMSS structure is invalid. It does not recompute the roots, so it
// trusts the key to be self-consistent.
func ParsePrivateKey(b []byte) (*PrivateKey, error) {
	if len(b) != PrivateKeySize {
		return nil, ErrInvalidKeySize
	}

	s := Structure{Shape: Shape(b[64]), Depth: b[65]}
	if err := s.validate(); err != nil {
		return nil, err
	}

	sk := PrivateKey{structure: s}
	copy(sk.skSeed[:], b[0:16])
	copy(sk.skPRF[:], b[16:32])
	copy(sk.pub.pkSeed[:], b[32:48])
	copy(sk.pub.slRoot[:], b[48:64])
	copy(sk.pub.sfRoot[:], b[66:82])

	return &sk, nil
}

// Serialize returns the 82-byte encoding
// sk_seed || sk_prf || pk_seed || sl_root || structure || sf_root.
func (sk *PrivateKey) Serialize() []byte {
	b := make([]byte, 0, PrivateKeySize)
	b = append(b, sk.skSeed[:]...)
	b = append(b, sk.skPRF[:]...)
	b = append(b, sk.pub.pkSeed[:]...)
	b = append(b, sk.pub.slRoot[:]...)
	b = append(b, byte(sk.structure.Shape), sk.structure.Depth)

	return append(b, sk.pub.sfRoot[:]...)
}

// PubKey returns the public key of sk.
func (sk *PrivateKey) PubKey() *PublicKey {
	pub := sk.pub
	return &pub
}

// Structure returns the FXMSS structure sk was generated with.
func (sk *PrivateKey) Structure() Structure {
	return sk.structure
}

// signOptions collects the optional inputs to Sign.
type signOptions struct {
	stateCtr *uint64
	auxRand  *node
}

// SignOption configures a call to Sign.
type SignOption func(*signOptions)

// WithStateCounter requests a stateful signature using state counter ctr,
// the number of stateful signatures the key has issued so far. If ctr
// selects no leaf, Sign falls back to a stateless signature.
//
// Signing two different messages with the same counter lets anyone forge
// signatures. The caller must persist the incremented counter before
// releasing the signature.
func WithStateCounter(ctr uint64) SignOption {
	return func(o *signOptions) {
		o.stateCtr = &ctr
	}
}

// WithAuxRand supplies 16 bytes of fresh randomness to a stateless
// signature, giving the hedged variant of SLH-DSA. Without it the stateless
// path is deterministic. The stateful path ignores it.
func WithAuxRand(r [16]byte) SignOption {
	return func(o *signOptions) {
		aux := node(r)
		o.auxRand = &aux
	}
}

// contextPrefix returns the two bytes 0x00 || len(ctx) that precede the
// context in every bound message.
func contextPrefix(ctx []byte) []byte {
	return []byte{0, byte(len(ctx))}
}

// Sign signs msg under context ctx. With WithStateCounter it produces a
// compact stateful signature when the counter selects a leaf, and otherwise
// a StatelessSignatureSize-byte stateless signature.
func (sk *PrivateKey) Sign(msg, ctx []byte, opts ...SignOption) ([]byte,
	error) {

	if len(ctx) > MaxContextSize {
		return nil, ErrContextTooLong
	}

	var o signOptions
	for _, opt := range opts {
		opt(&o)
	}

	if o.stateCtr != nil {
		index, height, ok := sk.structure.leafSelect(*o.stateCtr)
		if ok {
			return sk.signStateful(msg, ctx, index, height)
		}
	}

	return sk.signStateless(msg, ctx, o.auxRand), nil
}

// signStateless produces a stateless signature: the indicator byte
// FXMSSHeight followed by an SLH-DSA signature over sf_root || msg, which
// binds it to the stateful half of the key.
func (sk *PrivateKey) signStateless(msg, ctx []byte, auxRand *node) []byte {
	pkSeed := &sk.pub.pkSeed

	// The SLH-DSA message is 0x00 || len(ctx) || ctx || sf_root || msg.
	m := [][]byte{contextPrefix(ctx), ctx, sk.pub.sfRoot[:], msg}

	optRand := pkSeed
	if auxRand != nil {
		optRand = auxRand
	}

	r := prfMsgSL(&sk.skPRF, optRand, m)
	forsDigest, tree, leaf := digestMessage(&r, pkSeed, &sk.pub.slRoot, m)

	t := newHasher(pkSeed)

	sig := make([]byte, 0, StatelessSignatureSize)
	sig = append(sig, FXMSSHeight)
	sig = append(sig, r[:]...)

	forsStart := len(sig)
	sig = t.forsSign(sig, forsDigest[:], &sk.skSeed, 0, tree, leaf)
	forsPK := t.forsPubKeyFromSig(sig[forsStart:], forsDigest[:], 0, tree, leaf)

	return t.hypertreeSign(sig, &forsPK, &sk.skSeed, tree, leaf)
}

// digestMessage splits H_msg_sl into the FORS digest, the bottom-layer XMSS
// tree index and the FORS keypair index.
func digestMessage(r, pkSeed, slRoot *node, m [][]byte) ([forsDigestSize]byte,
	uint64, uint32) {

	digest := hMsgSL(r, pkSeed, slRoot, m)

	var forsDigest [forsDigestSize]byte
	copy(forsDigest[:], digest[:forsDigestSize])

	// The five tree-index bytes are read big-endian into the low bytes of
	// a uint64, then reduced to 36 bits.
	var treeBytes [8]byte
	copy(
		treeBytes[8-sphxDigestTreeIndexSize:],
		digest[forsDigestSize:forsDigestSize+sphxDigestTreeIndexSize],
	)
	tree := binary.BigEndian.Uint64(treeBytes[:]) &
		(1<<sphxTreeIndexBits - 1)

	leafBytes := digest[forsDigestSize+sphxDigestTreeIndexSize:]
	leaf := uint32(binary.BigEndian.Uint16(leafBytes)) &
		(1<<sphxXMSSHeight - 1)

	return forsDigest, tree, leaf
}

// leafIndexSize is the number of bytes encoding the index of a stateful leaf
// at the given depth.
func leafIndexSize(depth uint8) int {
	return (int(min(depth, fxmssIndexBits)) + 7) / 8
}

// signStateful produces a stateful signature with the WOTS+C leaf at
// (index, height):
//
//	height || R || index || counter || WOTS+C chains || auth path
//
// The digest binds sl_root and the context in the same way the stateless
// path binds sf_root.
func (sk *PrivateKey) signStateful(msg, ctx []byte, index uint64,
	height uint8) ([]byte, error) {

	pkSeed := &sk.pub.pkSeed
	m := [][]byte{contextPrefix(ctx), ctx, sk.pub.slRoot[:], msg}

	r := prfMsgSF(&sk.skPRF, pkSeed, height, index, m)
	digest := hMsgSF(&r, pkSeed, &sk.pub.sfRoot, height, index, m)

	depth := FXMSSHeight - height
	idxSize := leafIndexSize(depth)

	sig := make([]byte, 0, 1+n+idxSize+2+wotsCChainsSize+int(depth)*n)
	sig = append(sig, height)
	sig = append(sig, r[:]...)

	var idxBytes [8]byte
	binary.BigEndian.PutUint64(idxBytes[:], index)
	sig = append(sig, idxBytes[8-idxSize:]...)

	t := newHasher(pkSeed)

	sig, err := t.wotsCSign(
		sig, &digest, &sk.skSeed, height, index, sk.structure,
	)
	if err != nil {
		return nil, err
	}

	if sk.cache != nil {
		return sk.cache.authPath(
			sig, t, &sk.skSeed, index, sk.structure,
		), nil
	}

	return t.fxmssAuthPath(sig, &sk.skSeed, index, height, sk.structure),
		nil
}

// Verify reports whether sig is a valid SHRINCS signature on msg under
// context ctx and public key pk. Its first byte selects the stateless path
// (FXMSSHeight) or the stateful path at that leaf height. pk must be
// non-nil.
func Verify(msg, sig, ctx []byte, pk *PublicKey) bool {
	if len(sig) == 0 || len(ctx) > MaxContextSize {
		return false
	}

	if sig[0] == FXMSSHeight {
		return verifyStateless(msg, sig[1:], ctx, pk)
	}

	return verifyStateful(msg, sig, ctx, pk)
}

// verifyStateless checks the SLH-DSA part of a stateless signature.
func verifyStateless(msg, sig, ctx []byte, pk *PublicKey) bool {
	if len(sig) != sphxSignatureSize {
		return false
	}

	m := [][]byte{contextPrefix(ctx), ctx, pk.sfRoot[:], msg}

	r := node(sig[:n])
	forsSig := sig[n : n+forsSignatureSize]
	htSig := sig[n+forsSignatureSize:]

	forsDigest, tree, leaf := digestMessage(&r, &pk.pkSeed, &pk.slRoot, m)

	t := newHasher(&pk.pkSeed)
	forsPK := t.forsPubKeyFromSig(forsSig, forsDigest[:], 0, tree, leaf)

	return t.hypertreeRoot(&forsPK, htSig, tree, leaf) == pk.slRoot
}

// verifyStateful checks a stateful signature, whose first byte is the
// height of its WOTS+C leaf.
func verifyStateful(msg, sig, ctx []byte, pk *PublicKey) bool {
	if len(sig) < StatefulSignatureSizeMin ||
		len(sig) > StatefulSignatureSizeMax {

		return false
	}

	height := sig[0]
	depth := FXMSSHeight - height
	idxSize := leafIndexSize(depth)

	r := node(sig[1 : 1+n])

	var idxBytes [8]byte
	copy(idxBytes[8-idxSize:], sig[1+n:1+n+idxSize])
	index := binary.BigEndian.Uint64(idxBytes[:])

	// Below the index width, an index must fit in depth bits. At the
	// width or deeper every encoded index fits.
	if depth < fxmssIndexBits && index>>depth != 0 {
		return false
	}

	fxmssSig := sig[1+n+idxSize:]
	if len(fxmssSig) != 2+wotsCChainsSize+int(depth)*n {
		return false
	}

	m := [][]byte{contextPrefix(ctx), ctx, pk.slRoot[:], msg}
	digest := hMsgSF(&r, &pk.pkSeed, &pk.sfRoot, height, index, m)

	t := newHasher(&pk.pkSeed)
	root, ok := t.fxmssRootFromSig(index, height, fxmssSig, &digest)

	return ok && root == pk.sfRoot
}
