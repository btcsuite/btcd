// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"fmt"
)

// PayToMerkleRootScript returns the BIP-360 pay-to-merkle-root (P2MR) output
// script that commits to the given script tree Merkle root:
//
//	OP_2 OP_DATA_32 <merkle_root>
//
// The Merkle root is the BIP 341 script tree root: the TapHash of the root
// node of the tree (the TapLeaf hash for a single leaf, the TapBranch hash
// otherwise). Unlike a P2TR output, it is not combined with an internal key.
func PayToMerkleRootScript(merkleRoot []byte) ([]byte, error) {
	if len(merkleRoot) != payToMerkleRootDataSize {
		str := fmt.Sprintf("merkle root must be %d bytes, got %d",
			payToMerkleRootDataSize, len(merkleRoot))
		return nil, scriptError(ErrInvalidMerkleRootLen, str)
	}

	return payToWitnessP2MRScript(merkleRoot)
}

const (
	// P2MRControlBlockBaseSize is the size of a P2MR control block with an
	// empty Merkle path: just the control byte. Unlike a taproot control
	// block, it carries no internal key.
	P2MRControlBlockBaseSize = 1

	// P2MRControlBlockMaxSize is the maximum size of a P2MR control block:
	// the control byte and a Merkle path of ControlBlockMaxNodeCount (128)
	// nodes.
	P2MRControlBlockMaxSize = P2MRControlBlockBaseSize +
		ControlBlockNodeSize*ControlBlockMaxNodeCount
)

// P2MRControlBlock is the control block of a BIP-360 P2MR spend: the last
// witness element (before any annex), which proves that the revealed leaf
// script is committed to by the output's Merkle root.
//
// It is serialized as 1 + 32*m bytes, 0 <= m <= 128: a control byte holding
// the leaf version with its low bit set to 1, followed by the m sibling
// hashes on the path from the leaf to the root.
type P2MRControlBlock struct {
	// LeafVersion is the leaf version of the revealed script. Its low bit
	// is always 0.
	LeafVersion TapscriptLeafVersion

	// InclusionProof is the Merkle path from the leaf to the root, a
	// series of 32-byte sibling hashes ordered from the leaf upwards.
	InclusionProof []byte
}

// Depth returns m, the depth of the revealed leaf in the script tree, which
// is the number of hashes in the Merkle path.
func (c *P2MRControlBlock) Depth() int {
	return len(c.InclusionProof) / ControlBlockNodeSize
}

// ToBytes returns the serialized control block. The low bit of the control
// byte is always set, as BIP-360 requires.
func (c *P2MRControlBlock) ToBytes() []byte {
	b := make([]byte, 0, P2MRControlBlockBaseSize+len(c.InclusionProof))
	b = append(b, byte(c.LeafVersion&TaprootLeafMask)|0x01)

	return append(b, c.InclusionProof...)
}

// RootHash returns the Merkle root that the control block and the revealed
// leaf script commit to. It is computed exactly as for a taproot script path
// spend (BIP 341): the TapLeaf hash of the script, folded with each sibling
// through the sorted TapBranch hash.
func (c *P2MRControlBlock) RootHash(revealedScript []byte) []byte {
	cb := ControlBlock{
		LeafVersion:    c.LeafVersion,
		InclusionProof: c.InclusionProof,
	}

	return cb.RootHash(revealedScript)
}

// ParseP2MRControlBlock parses a serialized BIP-360 P2MR control block. It
// fails unless the control block is 1 + 32*m bytes for 0 <= m <= 128, and
// unless the low bit of the control byte is 1, for any leaf version.
func ParseP2MRControlBlock(ctrlBlock []byte) (*P2MRControlBlock, error) {
	switch {
	case len(ctrlBlock) < P2MRControlBlockBaseSize:
		str := fmt.Sprintf("min size is %v bytes, P2MR control block "+
			"is %v bytes", P2MRControlBlockBaseSize, len(ctrlBlock))
		return nil, scriptError(ErrControlBlockTooSmall, str)

	case len(ctrlBlock) > P2MRControlBlockMaxSize:
		str := fmt.Sprintf("max size is %v bytes, P2MR control block "+
			"is %v bytes", P2MRControlBlockMaxSize, len(ctrlBlock))
		return nil, scriptError(ErrControlBlockTooLarge, str)

	case (len(ctrlBlock)-P2MRControlBlockBaseSize)%
		ControlBlockNodeSize != 0:

		str := fmt.Sprintf("P2MR control block Merkle path is not a "+
			"multiple of 32 bytes: %v",
			len(ctrlBlock)-P2MRControlBlockBaseSize)
		return nil, scriptError(ErrControlBlockInvalidLength, str)

	case ctrlBlock[0]&0x01 != 0x01:
		str := fmt.Sprintf("P2MR control byte %#02x does not have its "+
			"low bit set", ctrlBlock[0])
		return nil, scriptError(ErrP2MRControlBlockParity, str)
	}

	// Copy the Merkle path so the control block does not alias the
	// caller's witness.
	proof := make([]byte, len(ctrlBlock)-P2MRControlBlockBaseSize)
	copy(proof, ctrlBlock[P2MRControlBlockBaseSize:])

	return &P2MRControlBlock{
		LeafVersion:    TapscriptLeafVersion(ctrlBlock[0] & TaprootLeafMask),
		InclusionProof: proof,
	}, nil
}

// VerifyP2MRLeafCommitment checks that the control block proves the revealed
// leaf script is committed to by the P2MR witness program: the Merkle root it
// computes must equal the 32-byte witness program.
func VerifyP2MRLeafCommitment(controlBlock *P2MRControlBlock,
	witnessProgram []byte, revealedScript []byte) error {

	root := controlBlock.RootHash(revealedScript)
	if !bytes.Equal(root, witnessProgram) {
		str := fmt.Sprintf("P2MR Merkle root %x does not match witness "+
			"program %x", root, witnessProgram)
		return scriptError(ErrWitnessProgramMismatch, str)
	}

	return nil
}
