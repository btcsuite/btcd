// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// p2mrTestLeaves returns n distinct base tapscript leaves.
func p2mrTestLeaves(n int) []TapLeaf {
	leaves := make([]TapLeaf, n)
	for i := range leaves {
		leaves[i] = NewBaseTapLeaf([]byte{
			OP_DATA_2, byte(i), byte(i >> 8), OP_DROP, OP_TRUE,
		})
	}

	return leaves
}

// requireP2MRTreeProofs checks that every proof of the tree proves its leaf
// against the tree's root, that the root is the root node's TapHash and that
// the output script commits to it.
func requireP2MRTreeProofs(t *testing.T, tree *P2MRScriptTree) {
	t.Helper()

	root := tree.MerkleRoot()
	require.Equal(t, tree.RootNode.TapHash(), root)

	pkScript, err := PayToMerkleRootScript(root[:])
	require.NoError(t, err)
	require.Equal(t, pkScript, tree.PkScript())

	for i, proof := range tree.LeafProofs {
		require.Equal(t, proof.LeafVersion,
			proof.ControlBlock.LeafVersion, "leaf %d", i)

		// Round trip through the serialized form, as a verifier
		// sees it.
		cb, err := ParseP2MRControlBlock(proof.ControlBlock.ToBytes())
		require.NoError(t, err, "leaf %d", i)
		require.NoError(t, VerifyP2MRLeafCommitment(
			cb, root[:], proof.Script,
		), "leaf %d", i)
	}
}

// TestAssembleP2MRScriptTree checks the list-of-leaves tree builder for every
// size up to 33 leaves: it has the shape of AssembleTaprootScriptTree, its
// proofs are in the order of the leaves given, and each proves its leaf.
func TestAssembleP2MRScriptTree(t *testing.T) {
	t.Parallel()

	for n := 1; n <= 33; n++ {
		leaves := p2mrTestLeaves(n)

		var opts []P2MRTreeOption
		if n == 1 {
			opts = append(opts, WithP2MRDepthZero())
		}
		tree, err := AssembleP2MRScriptTree(leaves, opts...)
		require.NoError(t, err, "%d leaves", n)

		require.Equal(t,
			AssembleTaprootScriptTree(leaves...).RootNode.TapHash(),
			tree.MerkleRoot(), "%d leaves", n)
		require.Len(t, tree.LeafProofs, n)
		for i := range leaves {
			require.Equal(t, leaves[i], tree.LeafProofs[i].TapLeaf,
				"%d leaves, leaf %d", n, i)

			proof, ok := tree.LeafProof(leaves[i])
			require.True(t, ok)
			require.Equal(t, &tree.LeafProofs[i], proof)
		}
		requireP2MRTreeProofs(t, tree)
	}

	_, ok := mustAssembleP2MRTree(t, p2mrTestLeaves(2)).LeafProof(
		NewBaseTapLeaf([]byte{OP_FALSE}),
	)
	require.False(t, ok)
}

// mustAssembleP2MRTree builds a P2MR tree from at least two leaves.
func mustAssembleP2MRTree(t *testing.T, leaves []TapLeaf) *P2MRScriptTree {
	t.Helper()

	tree, err := AssembleP2MRScriptTree(leaves)
	require.NoError(t, err)

	return tree
}

// TestP2MRScriptTreeDuplicateLeaves checks that equal leaves each get a proof
// of their own position. AssembleTaprootScriptTree indexes its proofs by leaf
// hash, which loses all but one copy.
func TestP2MRScriptTreeDuplicateLeaves(t *testing.T) {
	t.Parallel()

	leaf := NewBaseTapLeaf([]byte{OP_TRUE})
	other := NewBaseTapLeaf([]byte{OP_2})

	for _, leaves := range [][]TapLeaf{
		{leaf, leaf},
		{leaf, leaf, leaf},
		{leaf, other, leaf, other, leaf},
	} {
		tree := mustAssembleP2MRTree(t, leaves)
		require.Len(t, tree.LeafProofs, len(leaves))
		requireP2MRTreeProofs(t, tree)
	}

	// A nested shape with the same leaf at depths one and two has two
	// different proofs.
	tree, err := NewP2MRScriptTree(
		NewTapBranch(leaf, NewTapBranch(other, leaf)),
	)
	require.NoError(t, err)
	requireP2MRTreeProofs(t, tree)
	require.Equal(t, 1, tree.LeafProofs[0].ControlBlock.Depth())
	require.Equal(t, 2, tree.LeafProofs[2].ControlBlock.Depth())
}

// p2mrChainTree returns a tree of the given depth in which each branch has a
// leaf on its left, so that its deepest two leaves are at that depth.
func p2mrChainTree(depth int) TapNode {
	leaves := p2mrTestLeaves(depth + 1)

	var node TapNode = leaves[depth]
	for i := depth - 1; i >= 0; i-- {
		node = NewTapBranch(leaves[i], node)
	}

	return node
}

// TestP2MRScriptTreeDepth checks the 128-level limit: a leaf at depth 128 has
// a control block that a verifier accepts, one at depth 129 cannot.
func TestP2MRScriptTreeDepth(t *testing.T) {
	t.Parallel()

	tree, err := NewP2MRScriptTree(p2mrChainTree(ControlBlockMaxNodeCount))
	require.NoError(t, err)
	requireP2MRTreeProofs(t, tree)

	deepest := tree.LeafProofs[len(tree.LeafProofs)-1]
	require.Equal(t, ControlBlockMaxNodeCount, deepest.ControlBlock.Depth())
	require.Len(t, deepest.ControlBlock.ToBytes(), P2MRControlBlockMaxSize)

	_, err = NewP2MRScriptTree(p2mrChainTree(ControlBlockMaxNodeCount + 1))
	require.True(t, IsErrorCode(err, ErrP2MRInvalidScriptTree), "%v", err)
}

// TestP2MRScriptTreeInvalid checks the trees the builder refuses.
func TestP2MRScriptTreeInvalid(t *testing.T) {
	t.Parallel()

	good := NewBaseTapLeaf([]byte{OP_TRUE})
	var nilBranch *TapBranch

	tests := []struct {
		name string
		root TapNode
		code ErrorCode
	}{
		{"nil tree", nil, ErrP2MRInvalidScriptTree},
		{"nil branch pointer", nilBranch, ErrP2MRInvalidScriptTree},
		{
			"missing right child",
			NewTapBranch(good, nil),
			ErrP2MRInvalidScriptTree,
		},
		{
			"missing left child",
			NewTapBranch(nil, good),
			ErrP2MRInvalidScriptTree,
		},
		{
			"nested missing child",
			NewTapBranch(good, NewTapBranch(good, nilBranch)),
			ErrP2MRInvalidScriptTree,
		},
		{
			"empty leaf script",
			NewTapBranch(good, NewBaseTapLeaf(nil)),
			ErrP2MRInvalidScriptTree,
		},
		{
			"odd leaf version",
			NewTapBranch(good, NewTapLeaf(0xc1, []byte{OP_TRUE})),
			ErrP2MRInvalidScriptTree,
		},
		{
			"single leaf",
			good,
			ErrDiscourageP2MRDepthZero,
		},
		{
			"single leaf pointer",
			&good,
			ErrDiscourageP2MRDepthZero,
		},
	}

	for _, test := range tests {
		_, err := NewP2MRScriptTree(test.root)
		require.True(t, IsErrorCode(err, test.code), "%s: %v",
			test.name, err)
	}

	_, err := AssembleP2MRScriptTree(nil)
	require.True(t, IsErrorCode(err, ErrP2MRInvalidScriptTree), "%v", err)

	_, err = AssembleP2MRScriptTree([]TapLeaf{good})
	require.True(t, IsErrorCode(err, ErrDiscourageP2MRDepthZero), "%v",
		err)

	// An unknown even leaf version is fine.
	tree, err := NewP2MRScriptTree(
		NewTapBranch(good, NewTapLeaf(0xfa, []byte{OP_TRUE})),
	)
	require.NoError(t, err)
	requireP2MRTreeProofs(t, tree)
}

// TestP2MRLeafProofWitness checks the witness layout: initial stack, leaf
// script, control block.
func TestP2MRLeafProofWitness(t *testing.T) {
	t.Parallel()

	tree := mustAssembleP2MRTree(t, p2mrTestLeaves(3))
	proof := tree.LeafProofs[2]

	require.Equal(t, wire.TxWitness{
		proof.Script, proof.ControlBlock.ToBytes(),
	}, proof.Witness())
	require.Equal(t, wire.TxWitness{
		{0x01}, {}, proof.Script, proof.ControlBlock.ToBytes(),
	}, proof.Witness([]byte{0x01}, []byte{}))

	// The witness spends the output under the standard flags.
	require.NoError(t, p2mrTestSpend(
		tree.PkScript(), proof.Witness(), StandardVerifyFlags,
	))
}

// p2mrFuzzTree decodes fuzz input into a script tree. Each node takes one
// byte: an even byte is a leaf, followed by its leaf version (any byte, odd
// ones included) and a script of up to 7 bytes; an odd byte is a branch,
// followed by its left and right children. Missing input ends the tree with
// a leaf. It returns the root, the leaves in depth-first order with their
// depths, and the input it did not use.
func p2mrFuzzTree(data []byte, depth int) (TapNode, []TapLeaf, []int,
	[]byte) {

	next := func() byte {
		if len(data) == 0 {
			return 0
		}
		b := data[0]
		data = data[1:]

		return b
	}

	if len(data) == 0 || data[0]&1 == 0 {
		next()
		version := TapscriptLeafVersion(next())
		script := make([]byte, int(next()%8))
		for i := range script {
			script[i] = next()
		}
		leaf := NewTapLeaf(version, script)

		return leaf, []TapLeaf{leaf}, []int{depth}, data
	}

	next()
	left, leftLeaves, leftDepths, data := p2mrFuzzTree(data, depth+1)
	right, rightLeaves, rightDepths, data := p2mrFuzzTree(data, depth+1)

	return NewTapBranch(left, right),
		append(leftLeaves, rightLeaves...),
		append(leftDepths, rightDepths...), data
}

// FuzzP2MRScriptTree checks the tree builder on arbitrary trees: it accepts
// exactly the trees BIP-360 can spend (no empty script, no odd leaf version,
// no leaf deeper than 128, a single leaf only when asked), and every proof it
// returns is for the leaf at that position and proves it against the root
// that the tapscript code computes on its own.
func FuzzP2MRScriptTree(f *testing.F) {
	f.Add([]byte{}, false)
	f.Add([]byte{0x00, 0xc0, 0x01, 0x51}, true)
	f.Add([]byte{0x01, 0x00, 0xc0, 0x01, 0x51, 0x00, 0xc0, 0x01, 0x52},
		false)
	f.Add([]byte{0x01, 0x00, 0xc0, 0x00, 0x00, 0xc1, 0x01, 0x52}, false)
	f.Add([]byte{
		0x01, 0x00, 0xc0, 0x01, 0x51,
		0x01, 0x00, 0xfa, 0x01, 0x52, 0x00, 0xc0, 0x01, 0x51,
	}, false)
	// Chains with leaves at depths 128 and 129.
	for _, depth := range []int{128, 129} {
		chain := bytes.Repeat(
			[]byte{0x01, 0x00, 0xc0, 0x01, 0x51}, depth,
		)
		f.Add(append(chain, 0x00, 0xc0, 0x01, 0x52), false)
	}

	f.Fuzz(func(t *testing.T, data []byte, allowDepthZero bool) {
		root, leaves, depths, _ := p2mrFuzzTree(data, 0)

		wantOK := len(leaves) > 1 || allowDepthZero
		for i, leaf := range leaves {
			if len(leaf.Script) == 0 || leaf.LeafVersion&1 != 0 ||
				depths[i] > ControlBlockMaxNodeCount {

				wantOK = false
			}
		}

		var opts []P2MRTreeOption
		if allowDepthZero {
			opts = append(opts, WithP2MRDepthZero())
		}
		tree, err := NewP2MRScriptTree(root, opts...)
		if wantOK != (err == nil) {
			t.Fatalf("want ok %v, got err %v", wantOK, err)
		}
		if err != nil {
			return
		}

		rootHash := root.TapHash()
		if tree.MerkleRoot() != rootHash {
			t.Fatalf("root %v, want %v", tree.MerkleRoot(), rootHash)
		}
		if len(tree.LeafProofs) != len(leaves) {
			t.Fatalf("%d proofs for %d leaves", len(tree.LeafProofs),
				len(leaves))
		}
		for i, proof := range tree.LeafProofs {
			if !reflect.DeepEqual(proof.TapLeaf, leaves[i]) ||
				proof.ControlBlock.Depth() != depths[i] {

				t.Fatalf("proof %d is for %v at depth %d", i,
					proof.TapLeaf, proof.ControlBlock.Depth())
			}

			cb, err := ParseP2MRControlBlock(
				proof.ControlBlock.ToBytes(),
			)
			if err != nil {
				t.Fatalf("proof %d: %v", i, err)
			}
			err = VerifyP2MRLeafCommitment(
				cb, rootHash[:], leaves[i].Script,
			)
			if err != nil {
				t.Fatalf("proof %d: %v", i, err)
			}
		}
	})
}
