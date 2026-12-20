// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// p2mrTreeOptions holds the options for building a P2MR script tree.
type p2mrTreeOptions struct {
	allowDepthZero bool
}

// P2MRTreeOption is a functional option for NewP2MRScriptTree and
// AssembleP2MRScriptTree.
type P2MRTreeOption func(*p2mrTreeOptions)

// WithP2MRDepthZero allows a script tree made of a single leaf. BIP-360 lets
// wallet and relay policy discourage depth-zero trees, and btcd's default
// relay policy refuses their spends, so such trees are refused unless this
// option is given.
func WithP2MRDepthZero() P2MRTreeOption {
	return func(o *p2mrTreeOptions) {
		o.allowDepthZero = true
	}
}

// P2MRLeafProof is a leaf of a P2MR script tree, together with the control
// block that proves it is committed to by the tree's Merkle root.
type P2MRLeafProof struct {
	// TapLeaf is the leaf script and its leaf version.
	TapLeaf

	// ControlBlock proves that the leaf is committed to by the root.
	ControlBlock P2MRControlBlock
}

// Witness returns the witness that spends a P2MR output through this leaf:
// the given initial stack elements, followed by the leaf script and the
// serialized control block. The stack is what the leaf script expects, for
// instance a single signature for a "<key> OP_CHECKSIG" leaf.
func (p *P2MRLeafProof) Witness(stack ...[]byte) wire.TxWitness {
	witness := make(wire.TxWitness, 0, len(stack)+2)
	witness = append(witness, stack...)

	return append(witness, p.Script, p.ControlBlock.ToBytes())
}

// P2MRScriptTree is a BIP-360 script tree: the tree whose Merkle root a P2MR
// output commits to, and the inclusion proof of each of its leaves.
type P2MRScriptTree struct {
	// RootNode is the root of the script tree.
	RootNode TapNode

	// LeafProofs holds one proof per leaf, in depth-first, left to right
	// order. A leaf that appears more than once in the tree has one proof
	// per position.
	LeafProofs []P2MRLeafProof

	// merkleRoot is the TapHash of RootNode.
	merkleRoot chainhash.Hash
}

// MerkleRoot returns the Merkle root of the tree: the 32-byte witness program
// of the P2MR output that commits to it.
func (t *P2MRScriptTree) MerkleRoot() chainhash.Hash {
	return t.merkleRoot
}

// PkScript returns the P2MR output script that commits to the tree:
//
//	OP_2 OP_DATA_32 <merkle_root>
func (t *P2MRScriptTree) PkScript() []byte {
	// The root is always 32 bytes, so this cannot fail.
	pkScript, _ := payToWitnessP2MRScript(t.merkleRoot[:])
	return pkScript
}

// LeafProof returns the proof of the first leaf of the tree, in LeafProofs
// order, that has the given script and leaf version. It returns false if the
// tree has no such leaf.
func (t *P2MRScriptTree) LeafProof(leaf TapLeaf) (*P2MRLeafProof, bool) {
	leafHash := leaf.TapHash()
	for i := range t.LeafProofs {
		if t.LeafProofs[i].TapHash() == leafHash {
			return &t.LeafProofs[i], true
		}
	}

	return nil, false
}

// NewP2MRScriptTree builds a P2MR script tree of the given shape and computes
// the control block of each of its leaves. A leaf is a TapLeaf; any other
// node must have two non-nil children.
//
// It fails if the tree has no leaves, if a leaf has an odd leaf version (BIP 341 leaf versions are even, the low bit of the control
// byte is not part of it), or if a leaf is deeper than 128 levels, which no
// control block can prove. A single-leaf tree is refused unless the
// WithP2MRDepthZero option is given, because btcd's default relay policy
// refuses spends through a depth-zero tree.
//
// Unknown (non-0xc0) leaf versions are accepted, as BIP-360 requires.
func NewP2MRScriptTree(root TapNode,
	opts ...P2MRTreeOption) (*P2MRScriptTree, error) {

	var options p2mrTreeOptions
	for _, opt := range opts {
		opt(&options)
	}

	if isNilTapNode(root) {
		return nil, scriptError(ErrP2MRInvalidScriptTree,
			"P2MR requires a script tree with at least one leaf")
	}

	rootHash, proofs, err := p2mrTreeProofs(root, 0)
	if err != nil {
		return nil, err
	}

	if len(proofs) == 1 && !options.allowDepthZero {
		return nil, scriptError(ErrDiscourageP2MRDepthZero,
			"refusing a single-leaf P2MR script tree: spends "+
				"through a depth-zero tree are not standard")
	}

	// Each leaf collected its sibling hashes from the leaf upwards, which
	// is the order of a control block's Merkle path.
	for i := range proofs {
		proofs[i].ControlBlock.LeafVersion = proofs[i].LeafVersion
	}

	return &P2MRScriptTree{
		RootNode:   root,
		LeafProofs: proofs,
		merkleRoot: rootHash,
	}, nil
}

// AssembleP2MRScriptTree builds a P2MR script tree from a list of leaves,
// using the same tree shape as AssembleTaprootScriptTree, and computes the
// control block of each leaf. The returned tree's LeafProofs[i] is the proof
// of leaves[i]. It fails in the same cases as NewP2MRScriptTree.
func AssembleP2MRScriptTree(leaves []TapLeaf,
	opts ...P2MRTreeOption) (*P2MRScriptTree, error) {

	if len(leaves) == 0 {
		return nil, scriptError(ErrP2MRInvalidScriptTree,
			"P2MR requires a script tree with at least one leaf")
	}

	// AssembleTaprootScriptTree gives the shape of the tree. Its own
	// inclusion proofs are indexed by leaf hash and so are wrong for
	// duplicate leaves; NewP2MRScriptTree computes the proofs by
	// position instead.
	tree, err := NewP2MRScriptTree(
		AssembleTaprootScriptTree(leaves...).RootNode, opts...,
	)
	if err != nil {
		return nil, err
	}

	// The shape does not keep the leaves in depth-first order (with six
	// leaves, the last pair ends up on the left), so put the proofs back
	// in the order given. Equal leaves are interchangeable, as each proof
	// is valid for any copy of its leaf.
	proofs := make([]P2MRLeafProof, 0, len(leaves))
	used := make([]bool, len(tree.LeafProofs))
	for i := range leaves {
		leafHash := leaves[i].TapHash()

		found := false
		for j := range tree.LeafProofs {
			if used[j] || tree.LeafProofs[j].TapHash() != leafHash {
				continue
			}

			used[j], found = true, true
			proofs = append(proofs, tree.LeafProofs[j])

			break
		}
		if !found {
			return nil, fmt.Errorf("P2MR script tree has no "+
				"position for leaf %d", i)
		}
	}
	tree.LeafProofs = proofs

	return tree, nil
}

// isNilTapNode reports whether a tap node is missing: a nil interface or a
// nil pointer inside one.
func isNilTapNode(node TapNode) bool {
	if node == nil {
		return true
	}
	if branch, ok := node.(*TapBranch); ok && branch == nil {
		return true
	}
	if leaf, ok := node.(*TapLeaf); ok && leaf == nil {
		return true
	}

	return false
}

// p2mrTreeProofs returns the TapHash of the subtree rooted at node, at the
// given depth below the root, and the proof of each of its leaves in
// depth-first, left to right order. Each proof's Merkle path holds the
// sibling hashes from the leaf up to this subtree's root.
func p2mrTreeProofs(node TapNode, depth int) (chainhash.Hash,
	[]P2MRLeafProof, error) {

	if isNilTapNode(node) {
		return chainhash.Hash{}, nil, scriptError(
			ErrP2MRInvalidScriptTree,
			"P2MR script tree branch is missing a child",
		)
	}

	var (
		leaf   TapLeaf
		isLeaf bool
	)
	switch n := node.(type) {
	case TapLeaf:
		leaf, isLeaf = n, true
	case *TapLeaf:
		leaf, isLeaf = *n, true
	}

	if isLeaf {
		// An empty leaf script is allowed: BIP 341 does not forbid it,
		// and a tapscript leaf with an empty script is satisfied by an
		// initial stack of [0x01].
		if leaf.LeafVersion&^TaprootLeafMask != 0 {
			str := fmt.Sprintf("P2MR leaf version %#02x is odd",
				byte(leaf.LeafVersion))
			return chainhash.Hash{}, nil, scriptError(
				ErrP2MRInvalidScriptTree, str,
			)
		}

		return leaf.TapHash(), []P2MRLeafProof{{TapLeaf: leaf}}, nil
	}

	// The children of this node are one level deeper. A leaf at depth m
	// needs m hashes in its control block, at most 128.
	if depth >= ControlBlockMaxNodeCount {
		str := fmt.Sprintf("P2MR script tree is deeper than %d "+
			"levels", ControlBlockMaxNodeCount)
		return chainhash.Hash{}, nil, scriptError(
			ErrP2MRInvalidScriptTree, str,
		)
	}

	left, right := node.Left(), node.Right()
	if isNilTapNode(left) || isNilTapNode(right) {
		return chainhash.Hash{}, nil, scriptError(
			ErrP2MRInvalidScriptTree,
			"P2MR script tree branch is missing a child",
		)
	}

	leftHash, leftProofs, err := p2mrTreeProofs(left, depth+1)
	if err != nil {
		return chainhash.Hash{}, nil, err
	}
	rightHash, rightProofs, err := p2mrTreeProofs(right, depth+1)
	if err != nil {
		return chainhash.Hash{}, nil, err
	}

	// Every leaf below one child gains the other child's hash as the
	// next sibling on its way up.
	for i := range leftProofs {
		leftProofs[i].ControlBlock.InclusionProof = append(
			leftProofs[i].ControlBlock.InclusionProof,
			rightHash[:]...,
		)
	}
	for i := range rightProofs {
		rightProofs[i].ControlBlock.InclusionProof = append(
			rightProofs[i].ControlBlock.InclusionProof,
			leftHash[:]...,
		)
	}

	return tapBranchHash(leftHash[:], rightHash[:]),
		append(leftProofs, rightProofs...), nil
}
