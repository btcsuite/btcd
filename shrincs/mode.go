package shrincs

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
)

// A SHRINCS public key commits to two roots, and each signing path checks
// its signature against one of them while binding the other into the
// signed message as plain bytes. The verifier never checks that the other
// root belongs to a real tree. A key can therefore have one path switched
// off by putting, in place of that path's root, a value that no tree is
// known to reach. Mode is how this package builds and recognizes such keys.

var (
	// ErrStatelessDisabled is returned when a key whose stateless path is
	// disabled is asked for a stateless signature: Sign was called
	// without WithStateCounter, or with a counter past the last leaf.
	ErrStatelessDisabled = errors.New("shrincs: the key's stateless " +
		"path is disabled")

	// ErrStatefulDisabled is returned when a key whose stateful path is
	// disabled is asked for a stateful signature.
	ErrStatefulDisabled = errors.New("shrincs: the key's stateful path " +
		"is disabled")
)

// Mode says which signing paths a key can use.
type Mode uint8

const (
	// ModeBoth is an ordinary SHRINCS key, with both paths usable.
	ModeBoth Mode = 0

	// ModeStatefulOnly is a key whose stateless root is the disabled
	// root, so only stateful signatures verify under it.
	ModeStatefulOnly Mode = 1

	// ModeStatelessOnly is a key whose stateful root is the disabled
	// root, so only stateless signatures verify under it.
	ModeStatelessOnly Mode = 2
)

// String returns the name of the mode.
func (m Mode) String() string {
	switch m {
	case ModeBoth:
		return "both"
	case ModeStatefulOnly:
		return "stateful-only"
	case ModeStatelessOnly:
		return "stateless-only"
	default:
		return "unknown"
	}
}

// disabledRoot is the root that disables a path: sixteen zero bytes.
//
// To sign on a disabled path, a signer would need an authentication path
// that hashes to exactly this value. A maker can take one real leaf and
// vary a made-up sibling near the root, so each try costs about one hash,
// but hitting a fixed 16-byte value still takes about 2^128 tries. That
// holds even against the key's own maker, who chooses every other byte of
// the key. A root derived by hashing the other root would not: the maker
// could vary both sides until they met, a collision search far below
// 2^128. These figures are argued from the hash, not proven.
var disabledRoot node

const (
	// statefulOnlySeedTag and statelessOnlySeedTag derive the sk_seed of
	// a one-sided key from the seed's first 16 bytes. A one-sided key
	// therefore shares no secret tree with a key of another mode made
	// from the same seed. Without this, an ordinary key and a
	// stateful-only key from one seed would hold the same WOTS+C keys,
	// and signing with counter 0 under each would use one one-time key
	// twice.
	statefulOnlySeedTag  = "SHRINCS/stateful-only/sk_seed"
	statelessOnlySeedTag = "SHRINCS/stateless-only/sk_seed"
)

// modeSeed returns the sk_seed a key of the given mode uses, from the
// seed's first 16 bytes. An ordinary key uses them unchanged, as the
// specification does.
func modeSeed(seed []byte, mode Mode) node {
	var skSeed node
	if mode == ModeBoth {
		copy(skSeed[:], seed)
		return skSeed
	}

	tag := statefulOnlySeedTag
	if mode == ModeStatelessOnly {
		tag = statelessOnlySeedTag
	}

	mac := hmac.New(sha256.New, seed)
	mac.Write([]byte(tag))
	copy(skSeed[:], mac.Sum(nil))

	return skSeed
}

// Mode reports which paths can sign for pk: a path whose root is the
// disabled root, sixteen zero bytes, cannot. This is the check a third
// party runs to confirm that a key has only one path, and it needs nothing
// but the 48-byte public key.
//
// An ordinary key has a zero root with probability about 2^-128. A key
// whose two roots are both zero can sign nothing, and Mode reports it as
// ModeStatefulOnly, which is vacuously true.
func (pk *PublicKey) Mode() Mode {
	switch {
	case pk.slRoot == disabledRoot:
		return ModeStatefulOnly

	case pk.sfRoot == disabledRoot:
		return ModeStatelessOnly

	default:
		return ModeBoth
	}
}

// GenerateStatefulKey derives a key whose stateless path is disabled, from
// a 48-byte seed and the layout of its FXMSS tree. Its stateless root is
// the disabled root, so no stateless signature verifies under it, and Sign
// fails with ErrStatelessDisabled instead of falling back to the stateless
// path. Key generation skips the stateless half entirely.
//
// Once the counter passes the last leaf the key can sign nothing, and if
// the signer's state is lost it cannot sign safely at all. The key must be
// used where that is acceptable. A layout with no stateful leaf, such as
// Unbalanced(0), would give a key that can never sign, so it is rejected
// with ErrInvalidStructure.
func GenerateStatefulKey(seed []byte, tree Tree, opts ...KeyOption) (
	*PrivateKey, error) {

	if _, ok := tree.MaxStateCounter(); !ok {
		return nil, ErrInvalidStructure
	}

	return generateKey(seed, tree, ModeStatefulOnly, opts)
}

// GenerateStatelessKey derives a key whose stateful path is disabled from a
// 48-byte seed. Its stateful root is the disabled root, so no stateful
// signature verifies under it, and Sign fails with ErrStatefulDisabled when
// given WithStateCounter. Every signature it makes is
// StatelessSignatureSize bytes, and it needs no state.
//
// The key keeps a single-leaf layout, Unbalanced(0), only so that its
// secret key serializes in the usual form. It never signs with that leaf.
func GenerateStatelessKey(seed []byte) (*PrivateKey, error) {
	return generateKey(seed, Tree{}, ModeStatelessOnly, nil)
}
