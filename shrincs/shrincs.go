package shrincs

import (
	"encoding/binary"
	"errors"
	"sync"
)

var (
	// ErrInvalidStructure is returned for an FXMSS tree layout that
	// cannot be built: a balanced tree deeper than BXMSSMaxDepth, a join
	// that is too deep or too wide to address, or an encoding that
	// describes neither.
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
// specification, which forbid ever signing two different (msg, ctx) pairs
// with the same counter.
type PrivateKey struct {
	skSeed node
	skPRF  node
	pub    PublicKey
	tree   Tree

	// leaf is what the WOTS+C leaves are derived from. It is a function
	// of skSeed and tree, kept so that signing does not derive it again.
	leaf leafSecret

	// cache, if set, holds the FXMSS nodes stateful signing reads its
	// authentication paths from. It is never serialized.
	cache *nodeCache

	// topLeaves holds the leaves of the single XMSS tree of the top
	// hypertree layer, whose root is sl_root. That tree is the same for
	// every stateless signature, so key generation, or the first
	// stateless signature of a parsed key, computes the leaves and
	// later signatures reuse them. topOnce guards the computation, which
	// keeps concurrent stateless signing safe. The leaves are public
	// WOTS-TW keys and are never serialized.
	topOnce   sync.Once
	topLeaves []node
}

// GenerateKey derives a key pair from a 48-byte seed, which must come from a
// cryptographically secure random source, and the layout of its FXMSS tree.
// The cost grows with the number of leaves in the layout. The key can sign
// on both paths; GenerateStatefulKey and GenerateStatelessKey make keys
// with one path disabled.
func GenerateKey(seed []byte, tree Tree, opts ...KeyOption) (*PrivateKey,
	error) {

	return generateKey(seed, tree, ModeBoth, opts)
}

// generateKey derives a key of the given mode. A disabled path keeps the
// disabled root, and its half of the key is never computed.
func generateKey(seed []byte, tree Tree, mode Mode,
	opts []KeyOption) (*PrivateKey, error) {

	var o keyOptions
	for _, opt := range opts {
		opt(&o)
	}

	if len(seed) != SeedSize {
		return nil, ErrInvalidSeedSize
	}

	sk := PrivateKey{tree: tree}
	sk.skSeed = modeSeed(seed[0:16], mode)
	copy(sk.skPRF[:], seed[16:32])
	copy(sk.pub.pkSeed[:], seed[32:48])
	sk.leaf = newLeafSecret(&sk.skSeed, &sk.tree)

	if mode == ModeStatelessOnly {
		sk.pub.slRoot = slRoot(&sk.pub.pkSeed, sk.topLayerLeaves())
		sk.pub.sfRoot = disabledRoot

		return &sk, nil
	}

	// Building the node cache computes the stateful root on the way, so
	// a cached key never computes the tree twice.
	if o.nodeCache && tree.cacheable() {
		c, err := newNodeCache(
			&sk.pub.pkSeed, &sk.leaf, &sk.tree, cacheBottomLevels,
		)
		if err != nil {
			return nil, err
		}
		sk.pub.sfRoot = c.root
		sk.cache = c
	} else {
		t := newHasher(&sk.pub.pkSeed)
		sk.pub.sfRoot = t.fxmssNode(
			&sk.pub.pkSeed, &sk.leaf, &sk.tree, 0, 0,
		)
	}

	if mode == ModeStatefulOnly {
		sk.pub.slRoot = disabledRoot
	} else {
		sk.pub.slRoot = slRoot(&sk.pub.pkSeed, sk.topLayerLeaves())
	}

	return &sk, nil
}

// ParsePrivateKey parses a serialized secret key. A key with a prescribed
// layout is the specification's 82 bytes. A key whose layout was made with
// Join has the flag ShapeCustom in its structure bytes and the encoding of
// its tree after the 82nd byte. ParsePrivateKey rejects a key whose layout
// is invalid, and one whose structure bytes disagree with its tree. It does
// not recompute the roots, so it trusts the key to be self-consistent. The
// key's mode is read from its public key, as PublicKey.Mode does, so a key
// with a path disabled needs no extra bytes.
func ParsePrivateKey(b []byte) (*PrivateKey, error) {
	if len(b) < PrivateKeySize {
		return nil, ErrInvalidKeySize
	}

	s := Structure{Shape: Shape(b[64]), Depth: b[65]}

	var tree Tree
	if s.Shape == ShapeCustom {
		t, err := ParseTree(b[PrivateKeySize:])
		if err != nil {
			return nil, err
		}
		if t.Structure() != s {
			return nil, ErrInvalidStructure
		}
		tree = t
	} else {
		if len(b) != PrivateKeySize {
			return nil, ErrInvalidKeySize
		}
		t, err := s.Tree()
		if err != nil {
			return nil, err
		}
		tree = t
	}

	sk := PrivateKey{tree: tree}
	copy(sk.skSeed[:], b[0:16])
	copy(sk.skPRF[:], b[16:32])
	copy(sk.pub.pkSeed[:], b[32:48])
	copy(sk.pub.slRoot[:], b[48:64])
	copy(sk.pub.sfRoot[:], b[66:82])
	sk.leaf = newLeafSecret(&sk.skSeed, &sk.tree)

	return &sk, nil
}

// Serialize returns the encoding
// sk_seed || sk_prf || pk_seed || sl_root || structure || sf_root, which is
// the specification's 82 bytes, followed for a key whose layout was made
// with Join by the encoding of its tree.
func (sk *PrivateKey) Serialize() []byte {
	s := sk.tree.Structure()

	b := make([]byte, 0, PrivateKeySize)
	b = append(b, sk.skSeed[:]...)
	b = append(b, sk.skPRF[:]...)
	b = append(b, sk.pub.pkSeed[:]...)
	b = append(b, sk.pub.slRoot[:]...)
	b = append(b, byte(s.Shape), s.Depth)
	b = append(b, sk.pub.sfRoot[:]...)
	if s.Shape == ShapeCustom {
		b = sk.tree.appendTo(b)
	}

	return b
}

// PubKey returns the public key of sk.
func (sk *PrivateKey) PubKey() *PublicKey {
	pub := sk.pub
	return &pub
}

// Tree returns the layout of the FXMSS tree sk was generated with.
func (sk *PrivateKey) Tree() Tree {
	return sk.tree
}

// Mode returns which paths sk can sign with.
func (sk *PrivateKey) Mode() Mode {
	return sk.pub.Mode()
}

// Structure returns the two structure bytes of the serialized key.
func (sk *PrivateKey) Structure() Structure {
	return sk.tree.Structure()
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
// selects no leaf, Sign falls back to a stateless signature, or fails with
// ErrStatelessDisabled for a stateful-only key.
//
// Signing two different (msg, ctx) pairs with the same counter lets anyone
// forge signatures, even when only ctx differs. The caller must persist the
// incremented counter before releasing the signature.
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
// a StatelessSignatureSize-byte stateless signature. A key with a path
// disabled never signs on it: Sign fails with ErrStatelessDisabled or
// ErrStatefulDisabled instead.
func (sk *PrivateKey) Sign(msg, ctx []byte, opts ...SignOption) ([]byte,
	error) {

	if len(ctx) > MaxContextSize {
		return nil, ErrContextTooLong
	}

	var o signOptions
	for _, opt := range opts {
		opt(&o)
	}

	// Each path checks its own root rather than the key's Mode, so a
	// parsed key whose two roots are both disabled signs on neither.
	if o.stateCtr != nil {
		if sk.pub.sfRoot == disabledRoot {
			return nil, ErrStatefulDisabled
		}
		if leaf, ok := sk.tree.Leaf(*o.stateCtr); ok {
			return sk.signStateful(msg, ctx, leaf)
		}
	}

	if sk.pub.slRoot == disabledRoot {
		return nil, ErrStatelessDisabled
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

	sig := make([]byte, StatelessSignatureSize)
	sig[0] = FXMSSHeight
	copy(sig[1:], r[:])
	sphxSign(
		sig[1+n:], pkSeed, &sk.skSeed, forsDigest[:], tree, leaf,
		sk.topLayerLeaves(),
	)

	return sig
}

// topLayerLeaves returns the leaves of the top hypertree layer's XMSS tree,
// computing them on all CPUs the first time it is called.
func (sk *PrivateKey) topLayerLeaves() []node {
	sk.topOnce.Do(func() {
		sk.topLeaves = parLeaves(
			&sk.pub.pkSeed, 1<<sphxXMSSHeight,
			func(t *hasher, i int) node {
				return t.wotsTWPubKey(
					&sk.skSeed, sphxLayerCount-1, 0, uint32(i),
				)
			},
		)
	})

	return sk.topLeaves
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

	leafStart := sphxDigestPrefixSize - sphxDigestLeafIndexSize
	leafBytes := digest[leafStart:sphxDigestPrefixSize]
	leaf := uint32(binary.BigEndian.Uint16(leafBytes)) &
		(1<<sphxXMSSHeight - 1)

	return forsDigest, tree, leaf
}

// leafIndexSize is the number of bytes encoding the index of a stateful leaf
// at the given depth.
func leafIndexSize(depth uint8) int {
	return (int(min(depth, fxmssIndexBits)) + 7) / 8
}

// signStateful produces a stateful signature with the given WOTS+C leaf:
//
//	height || R || index || counter || WOTS+C chains || auth path
//
// The digest binds sl_root and the context in the same way the stateless
// path binds sf_root.
func (sk *PrivateKey) signStateful(msg, ctx []byte, leaf Leaf) ([]byte,
	error) {

	index, height := leaf.index, FXMSSHeight-leaf.depth

	pkSeed := &sk.pub.pkSeed
	m := [][]byte{contextPrefix(ctx), ctx, sk.pub.slRoot[:], msg}

	r := prfMsgSF(&sk.skPRF, pkSeed, height, index, m)
	digest := hMsgSF(&r, pkSeed, &sk.pub.sfRoot, height, index, m)

	idxSize := leafIndexSize(leaf.depth)

	sig := make([]byte, 0, leaf.SignatureSize())
	sig = append(sig, height)
	sig = append(sig, r[:]...)

	var idxBytes [8]byte
	binary.BigEndian.PutUint64(idxBytes[:], index)
	sig = append(sig, idxBytes[8-idxSize:]...)

	t := newHasher(pkSeed)

	sig, err := t.wotsCSign(sig, &digest, &sk.leaf, height, index)
	if err != nil {
		return nil, err
	}

	if sk.cache != nil {
		return sk.cache.authPath(
			sig, pkSeed, &sk.leaf, &sk.tree, leaf,
		), nil
	}

	return t.fxmssAuthPath(sig, pkSeed, &sk.leaf, &sk.tree, leaf), nil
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
