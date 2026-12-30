package shrincs

// Parameters fixed by the SHRINCS specification. Each name matches the
// constant of the same name in the reference implementation.
const (
	// wotsCChainBits is the Winternitz parameter, in bits, of the WOTS+C
	// one-time signatures on the stateful path.
	wotsCChainBits = 4

	// wotsTWChainBits is the Winternitz parameter, in bits, of the WOTS-TW
	// one-time signatures on the stateless path.
	wotsTWChainBits = 4

	// sphxLayerCount is the number of XMSS layers in the stateless
	// hypertree.
	sphxLayerCount = 5

	// sphxXMSSHeight is the height of each XMSS tree in the hypertree.
	sphxXMSSHeight = 9

	// sphxFORSHeight is the height of each FORS tree.
	sphxFORSHeight = 13

	// sphxFORSCount is the number of FORS trees in a FORS key.
	sphxFORSCount = 10

	// FXMSSHeight is the height of the virtual FXMSS tree. The height of a
	// stateful leaf is FXMSSHeight minus its depth, and the indicator
	// byte FXMSSHeight marks a stateless signature.
	FXMSSHeight = 255

	// BXMSSMaxDepth is the largest depth a balanced FXMSS tree may have.
	BXMSSMaxDepth = fxmssIndexBits

	// fxmssIndexBits is the width of an FXMSS node index.
	fxmssIndexBits = 32

	// n is the hash output size in bytes used throughout the scheme.
	n = 16
)

// Constants derived from the parameters above. The reference implementation
// computes these at import time; here they are written out and checked
// against the same formulas in the tests.
const (
	// wotsTWChainCount1 is the number of message chains in WOTS-TW.
	wotsTWChainCount1 = (128 + wotsTWChainBits - 1) / wotsTWChainBits

	// wotsTWChecksumMax is the largest checksum a WOTS-TW message can
	// produce.
	wotsTWChecksumMax = wotsTWChainCount1 * (1<<wotsTWChainBits - 1)

	// wotsTWChainCount2 is the number of checksum chains in WOTS-TW. The
	// checksum maximum of 480 needs 9 bits, which is 3 base-16 digits.
	wotsTWChainCount2 = 3

	// wotsTWChainCount is the total number of chains in WOTS-TW.
	wotsTWChainCount = wotsTWChainCount1 + wotsTWChainCount2

	// wotsTWChainsSize is the byte size of a WOTS-TW signature.
	wotsTWChainsSize = wotsTWChainCount * n

	// wotsCChainCount is the number of chains in WOTS+C.
	wotsCChainCount = (128 + wotsCChainBits - 1) / wotsCChainBits

	// wotsCChainsSize is the byte size of the chain part of a WOTS+C
	// signature.
	wotsCChainsSize = wotsCChainCount * n

	// wotsCConstantSum is the sum every WOTS+C index set must have. The
	// final term of the reference formula, 2**(4*32 - 128), is 1.
	wotsCConstantSum = ((wotsCChainCount-1)*(1<<wotsCChainBits-1) +
		1<<wotsCChainBits - 1 + 1) / 2

	// sphxXMSSSignatureSize is the size of one hypertree layer signature.
	sphxXMSSSignatureSize = wotsTWChainsSize + n*sphxXMSSHeight

	// hypertreeSignatureSize is the size of a full hypertree signature.
	hypertreeSignatureSize = sphxLayerCount * sphxXMSSSignatureSize

	// fxmssSignatureSizeMin is the size of an FXMSS signature at depth 1.
	fxmssSignatureSizeMin = 2 + wotsCChainsSize + n

	// fxmssSignatureSizeMax is the size of an FXMSS signature at depth
	// FXMSSHeight.
	fxmssSignatureSizeMax = 2 + wotsCChainsSize + n*FXMSSHeight

	// StatefulSignatureSizeMin is the smallest stateful SHRINCS signature.
	StatefulSignatureSizeMin = 1 + n + 1 + fxmssSignatureSizeMin

	// StatefulSignatureSizeMax is the largest stateful SHRINCS signature.
	StatefulSignatureSizeMax = 1 + n + fxmssIndexBits/8 + fxmssSignatureSizeMax

	// forsDigestSize is the number of digest bytes consumed by FORS.
	forsDigestSize = (sphxFORSCount*sphxFORSHeight + 7) / 8

	// forsSignatureSize is the size of a FORS signature.
	forsSignatureSize = n * sphxFORSCount * (sphxFORSHeight + 1)

	// sphxTreeIndexBits is the number of bits selecting a bottom-layer
	// XMSS tree.
	sphxTreeIndexBits = sphxXMSSHeight * (sphxLayerCount - 1)

	// sphxDigestTreeIndexSize is the number of digest bytes holding the
	// tree index.
	sphxDigestTreeIndexSize = (sphxTreeIndexBits + 7) / 8

	// sphxDigestLeafIndexSize is the number of digest bytes holding the
	// leaf index.
	sphxDigestLeafIndexSize = (sphxXMSSHeight + 7) / 8

	// sphxDigestPrefixSize is the number of digest bytes consumed in all.
	sphxDigestPrefixSize = forsDigestSize + sphxDigestTreeIndexSize +
		sphxDigestLeafIndexSize

	// sphxSignatureSize is the size of an SLH-DSA signature.
	sphxSignatureSize = n + forsSignatureSize + hypertreeSignatureSize

	// StatelessSignatureSize is the size of every stateless SHRINCS
	// signature.
	StatelessSignatureSize = 1 + sphxSignatureSize
)

// Key and seed sizes.
const (
	// SeedSize is the size of the random seed GenerateKey consumes.
	SeedSize = 3 * n

	// PublicKeySize is the size of a serialized public key.
	PublicKeySize = 3 * n

	// PrivateKeySize is the size of a serialized private key.
	PrivateKeySize = 5*n + 2

	// MaxContextSize is the largest context string Sign and Verify accept.
	MaxContextSize = 255
)

// Address types, one per tweakable hash or PRF call site.
const (
	slWOTSTWHash  = 0
	slWOTSTWPK    = 1
	slXMSSTree    = 2
	slFORSTree    = 3
	slFORSRoots   = 4
	slWOTSTWPRF   = 5
	slFORSPRF     = 6
	sfWOTSCHash   = 16
	sfWOTSCPK     = 17
	sfFXMSSTree   = 18
	sfWOTSCPRF    = 21
	sfWOTSCGrind  = 22
	addressSize   = 22
	grindAddrSize = 10
)

// The compiler rejects a negative array length, so these lines fail the
// build if the stateful path could ever produce a signature at least as
// large as the stateless one.
var _ [StatelessSignatureSize - StatefulSignatureSizeMax - 1]struct{}
