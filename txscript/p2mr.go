// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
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
