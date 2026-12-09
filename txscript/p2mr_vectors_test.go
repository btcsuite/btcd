// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
)

// bip360VectorDigests pins the SHA-256 digest of each BIP-360 vector file in
// data/bip360. See data/bip360/README.md for where they come from.
var bip360VectorDigests = map[string]string{
	"p2mr_construction.json": "ff5aa68096f02e2178c7101335a748aa5ca0" +
		"ebe435e5fea8867157576d8b9ddf",
	"p2mr_pqc_construction.json": "a576c784a52dcd0cf93437c2783dffd34a62" +
		"2cff2c4dfbc61d319eeccc16f758",
	"p2mr_spending.json": "bca15a135e333dbde88e9f6a3f7db9dfcbc4707795" +
		"ec1a95233085e7e8a3c357",
}

// readBIP360Vectors returns the contents of the named BIP-360 vector file
// after checking it against its pinned digest.
func readBIP360Vectors(t *testing.T, name string) []byte {
	t.Helper()

	want, ok := bip360VectorDigests[name]
	require.True(t, ok, "no pinned digest for %v", name)

	raw, err := os.ReadFile(filepath.Join("data", "bip360", name))
	require.NoError(t, err)

	digest := sha256.Sum256(raw)
	require.Equal(t, want, hex.EncodeToString(digest[:]),
		"%v does not match its pinned digest", name)

	return raw
}

// p2mrConstructionVector is one entry of p2mr_construction.json or
// p2mr_pqc_construction.json.
type p2mrConstructionVector struct {
	ID        string `json:"id"`
	Objective string `json:"objective"`
	Given     struct {
		InternalPubkey *string         `json:"internalPubkey"`
		ScriptTree     json.RawMessage `json:"scriptTree"`
	} `json:"given"`
	Intermediary struct {
		LeafHashes []string `json:"leafHashes"`
		MerkleRoot *string  `json:"merkleRoot"`
	} `json:"intermediary"`
	Expected struct {
		ScriptPubKey            *string  `json:"scriptPubKey"`
		BIP350Address           *string  `json:"bip350Address"`
		ScriptPathControlBlocks []string `json:"scriptPathControlBlocks"`
		Error                   *string  `json:"error"`
	} `json:"expected"`
}

// p2mrVectorLeaf is a leaf of a vector script tree.
type p2mrVectorLeaf struct {
	ID          int    `json:"id"`
	Script      string `json:"script"`
	LeafVersion uint8  `json:"leafVersion"`
}

// p2mrTestLeaf is a leaf of a decoded vector script tree, together with the
// sibling hashes on its path to the root, ordered from the leaf upwards.
type p2mrTestLeaf struct {
	leaf     TapLeaf
	siblings []chainhash.Hash
}

// decodeP2MRVectorTree decodes a vector script tree, in which a leaf is a JSON
// object and a branch is a JSON array of exactly two nodes. It returns the
// root node and the leaves in declaration order (depth first, left before
// right), which is the order the vectors list leaf hashes and control blocks
// in.
func decodeP2MRVectorTree(raw json.RawMessage) (TapNode, []p2mrTestLeaf,
	error) {

	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, nil, fmt.Errorf("empty tree node")
	}

	switch raw[0] {
	case '{':
		var l p2mrVectorLeaf
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, nil, err
		}
		script, err := hex.DecodeString(l.Script)
		if err != nil {
			return nil, nil, err
		}
		leaf := NewTapLeaf(TapscriptLeafVersion(l.LeafVersion), script)

		return leaf, []p2mrTestLeaf{{leaf: leaf}}, nil

	case '[':
		var children []json.RawMessage
		if err := json.Unmarshal(raw, &children); err != nil {
			return nil, nil, err
		}
		if len(children) != 2 {
			return nil, nil, fmt.Errorf("branch has %d children, "+
				"want 2", len(children))
		}

		left, leftLeaves, err := decodeP2MRVectorTree(children[0])
		if err != nil {
			return nil, nil, err
		}
		right, rightLeaves, err := decodeP2MRVectorTree(children[1])
		if err != nil {
			return nil, nil, err
		}

		// Every leaf below one child gains the other child's hash as
		// its next sibling on the way up.
		leftHash, rightHash := left.TapHash(), right.TapHash()
		for i := range leftLeaves {
			leftLeaves[i].siblings = append(
				leftLeaves[i].siblings, rightHash,
			)
		}
		for i := range rightLeaves {
			rightLeaves[i].siblings = append(
				rightLeaves[i].siblings, leftHash,
			)
		}

		return NewTapBranch(left, right),
			append(leftLeaves, rightLeaves...), nil

	default:
		return nil, nil, fmt.Errorf("unexpected tree node %q", raw)
	}
}

// p2mrTestControlBlock serializes a BIP-360 control block for a leaf: the
// leaf version with the low bit set, then the Merkle path.
func p2mrTestControlBlock(l p2mrTestLeaf) []byte {
	cb := []byte{byte(l.leaf.LeafVersion) | 0x01}
	for _, sibling := range l.siblings {
		cb = append(cb, sibling[:]...)
	}

	return cb
}

// loadP2MRConstructionVectors reads and decodes one of the construction
// vector files.
func loadP2MRConstructionVectors(t *testing.T,
	name string) []p2mrConstructionVector {

	t.Helper()

	var file struct {
		Version     int                      `json:"version"`
		TestVectors []p2mrConstructionVector `json:"test_vectors"`
	}
	require.NoError(t, json.Unmarshal(readBIP360Vectors(t, name), &file))
	require.Equal(t, 1, file.Version)
	require.NotEmpty(t, file.TestVectors)

	return file.TestVectors
}

// TestBIP360ConstructionVectors checks every official BIP-360 construction
// vector: btcd's tapscript tree code computes its leaf hashes, Merkle root and
// control blocks, and the P2MR script and address code produce its
// scriptPubKey and address.
func TestBIP360ConstructionVectors(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"p2mr_construction.json", "p2mr_pqc_construction.json",
	} {
		for _, v := range loadP2MRConstructionVectors(t, name) {
			t.Run(name+"/"+v.ID, func(t *testing.T) {
				t.Parallel()
				checkP2MRConstructionVector(t, v)
			})
		}
	}
}

func checkP2MRConstructionVector(t *testing.T, v p2mrConstructionVector) {
	// Error vectors describe inputs that a P2MR construction API must
	// refuse: an internal key, or no script tree at all. They carry no
	// leaf hashes, root or control blocks to compare against.
	if v.Expected.Error != nil {
		require.Nil(t, v.Intermediary.MerkleRoot)
		require.Empty(t, v.Intermediary.LeafHashes)
		require.Empty(t, v.Expected.ScriptPathControlBlocks)
		require.Nil(t, v.Expected.BIP350Address)

		// Both error vectors have a null script tree. The tree
		// builder takes no internal key at all, so the internal key
		// vector can only be expressed as its (null) tree, which the
		// builder refuses.
		require.Equal(t, "null",
			string(bytes.TrimSpace(v.Given.ScriptTree)))

		_, err := NewP2MRScriptTree(nil)
		require.True(t, IsErrorCode(err, ErrP2MRInvalidScriptTree),
			"%v", err)
		if v.Given.InternalPubkey == nil {
			require.ErrorContains(t, err, *v.Expected.Error)
		}

		return
	}

	root, leaves, err := decodeP2MRVectorTree(v.Given.ScriptTree)
	require.NoError(t, err)

	// Leaf hashes, in declaration order.
	leafHashes := make([]string, len(leaves))
	for i, l := range leaves {
		h := l.leaf.TapHash()
		leafHashes[i] = hex.EncodeToString(h[:])
	}
	require.Equal(t, v.Intermediary.LeafHashes, leafHashes)

	// The Merkle root is the TapHash of the root node: the leaf hash for
	// a single leaf, otherwise the top TapBranch hash. There is no
	// internal key and no TapTweak.
	rootHash := root.TapHash()
	require.NotNil(t, v.Intermediary.MerkleRoot)
	require.Equal(t, *v.Intermediary.MerkleRoot,
		hex.EncodeToString(rootHash[:]))

	// scriptPubKey: OP_2 OP_DATA_32 <root>.
	require.NotNil(t, v.Expected.ScriptPubKey)
	pkScript, err := PayToMerkleRootScript(rootHash[:])
	require.NoError(t, err)
	require.Equal(t, *v.Expected.ScriptPubKey, hex.EncodeToString(pkScript))
	require.True(t, IsPayToMerkleRoot(pkScript))
	require.Equal(t, WitnessV2P2MRTy, GetScriptClass(pkScript))

	// The scriptPubKey maps to the vector's mainnet address, and back.
	require.NotNil(t, v.Expected.BIP350Address)
	class, addrs, _, err := ExtractPkScriptAddrs(
		pkScript, &chaincfg.MainNetParams,
	)
	require.NoError(t, err)
	require.Equal(t, WitnessV2P2MRTy, class)
	require.Len(t, addrs, 1)
	require.Equal(t, *v.Expected.BIP350Address, addrs[0].EncodeAddress())

	addr, err := address.DecodeAddress(
		*v.Expected.BIP350Address, &chaincfg.MainNetParams,
	)
	require.NoError(t, err)
	addrScript, err := PayToAddrScript(addr)
	require.NoError(t, err)
	require.Equal(t, pkScript, addrScript)

	// Control blocks, in declaration order.
	controlBlocks := make([]string, len(leaves))
	for i, l := range leaves {
		controlBlocks[i] = hex.EncodeToString(p2mrTestControlBlock(l))
	}
	require.Equal(t, v.Expected.ScriptPathControlBlocks, controlBlocks)

	// Each expected control block parses, re-serializes to the same bytes
	// and proves that its leaf is committed to by the root.
	for i, cbHex := range v.Expected.ScriptPathControlBlocks {
		raw, err := hex.DecodeString(cbHex)
		require.NoError(t, err)

		cb, err := ParseP2MRControlBlock(raw)
		require.NoError(t, err)
		require.Equal(t, raw, cb.ToBytes())
		require.Equal(t, len(leaves[i].siblings), cb.Depth())
		require.Equal(t, leaves[i].leaf.LeafVersion, cb.LeafVersion)

		require.NoError(t, VerifyP2MRLeafCommitment(
			cb, rootHash[:], leaves[i].leaf.Script,
		))
	}

	// The P2MR tree builder computes the same root, output script and
	// control blocks. It refuses a single-leaf tree unless asked.
	var opts []P2MRTreeOption
	if len(leaves) == 1 {
		_, err := NewP2MRScriptTree(root)
		require.True(t, IsErrorCode(err, ErrDiscourageP2MRDepthZero),
			"%v", err)

		opts = append(opts, WithP2MRDepthZero())
	}
	tree, err := NewP2MRScriptTree(root, opts...)
	require.NoError(t, err)
	require.Equal(t, rootHash, tree.MerkleRoot())
	require.Equal(t, pkScript, tree.PkScript())
	require.Len(t, tree.LeafProofs, len(leaves))
	for i, proof := range tree.LeafProofs {
		require.Equal(t, leaves[i].leaf, proof.TapLeaf)
		require.Equal(t, v.Expected.ScriptPathControlBlocks[i],
			hex.EncodeToString(proof.ControlBlock.ToBytes()))
	}
}
