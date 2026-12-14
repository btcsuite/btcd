// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/txscript/v2"
)

// maxTreeJSONDepth bounds the nesting of a JSON script tree. It is more than
// the 128 levels a P2MR control block can prove, so that the tree builder,
// not the parser, reports trees that are too deep.
const maxTreeJSONDepth = txscript.ControlBlockMaxNodeCount + 2

// treeOptions are the options that describe a script tree.
type treeOptions struct {
	Tree           string   `long:"tree" description:"Script tree as JSON, in the format of the BIP-360 test vectors"`
	Leaves         []string `long:"leaf" description:"Base (0xc0) leaf script as hex; repeat for each leaf"`
	AllowDepthZero bool     `long:"allow-depth-zero" description:"Allow a single-leaf tree, which BIP-360 makes anyone-can-spend"`
}

// build returns the P2MR script tree the options describe.
func (o *treeOptions) build() (*txscript.P2MRScriptTree, error) {
	var opts []txscript.P2MRTreeOption
	if o.AllowDepthZero {
		opts = append(opts, txscript.WithP2MRDepthZero())
	}

	switch {
	case o.Tree != "" && len(o.Leaves) != 0:
		return nil, fmt.Errorf("give either --tree or --leaf, not both")

	case o.Tree != "":
		root, err := parseTreeJSON(json.RawMessage(o.Tree), 0)
		if err != nil {
			return nil, err
		}

		return txscript.NewP2MRScriptTree(root, opts...)

	case len(o.Leaves) != 0:
		leaves := make([]txscript.TapLeaf, len(o.Leaves))
		for i, leafHex := range o.Leaves {
			script, err := hex.DecodeString(leafHex)
			if err != nil {
				return nil, fmt.Errorf("leaf %d: %w", i, err)
			}
			leaves[i] = txscript.NewBaseTapLeaf(script)
		}

		return txscript.AssembleP2MRScriptTree(leaves, opts...)

	default:
		return nil, fmt.Errorf("give the script tree with --tree or " +
			"--leaf")
	}
}

// jsonLeaf is a leaf of a JSON script tree. Other fields, such as the "id"
// and "asm" of the test vectors, are ignored.
type jsonLeaf struct {
	Script      *string `json:"script"`
	LeafVersion *uint8  `json:"leafVersion"`
}

// parseTreeJSON parses a JSON script tree node at the given depth: an object
// for a leaf, an array of two nodes for a branch.
func parseTreeJSON(raw json.RawMessage, depth int) (txscript.TapNode, error) {
	if depth > maxTreeJSONDepth {
		return nil, fmt.Errorf("script tree is nested more than %d "+
			"levels", maxTreeJSONDepth)
	}

	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty script tree node")
	}

	switch raw[0] {
	case '{':
		var l jsonLeaf
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, err
		}
		if l.Script == nil {
			return nil, fmt.Errorf("leaf has no script: %s", raw)
		}
		script, err := hex.DecodeString(*l.Script)
		if err != nil {
			return nil, fmt.Errorf("leaf script: %w", err)
		}

		version := txscript.BaseLeafVersion
		if l.LeafVersion != nil {
			version = txscript.TapscriptLeafVersion(*l.LeafVersion)
		}

		return txscript.NewTapLeaf(version, script), nil

	case '[':
		var children []json.RawMessage
		if err := json.Unmarshal(raw, &children); err != nil {
			return nil, err
		}
		if len(children) != 2 {
			return nil, fmt.Errorf("branch has %d children, want 2",
				len(children))
		}

		left, err := parseTreeJSON(children[0], depth+1)
		if err != nil {
			return nil, err
		}
		right, err := parseTreeJSON(children[1], depth+1)
		if err != nil {
			return nil, err
		}

		return txscript.NewTapBranch(left, right), nil

	case 'n':
		// The vectors' error cases have a null tree, which the
		// tree builder refuses.
		if string(raw) == "null" {
			return nil, nil
		}
	}

	return nil, fmt.Errorf("unexpected script tree node %q", raw)
}

// treeLeafOutput describes a leaf of the tree and how to spend through it.
type treeLeafOutput struct {
	Script       string `json:"script"`
	LeafVersion  uint8  `json:"leafVersion"`
	LeafHash     string `json:"leafHash"`
	Depth        int    `json:"depth"`
	ControlBlock string `json:"controlBlock"`
}

// treeOutput is what the tree command prints.
type treeOutput struct {
	Network      string           `json:"network"`
	MerkleRoot   string           `json:"merkleRoot"`
	ScriptPubKey string           `json:"scriptPubKey"`
	Address      string           `json:"address"`
	Leaves       []treeLeafOutput `json:"leaves"`
}

// treeCommand is the tree command.
type treeCommand struct {
	treeOptions

	app *app
}

// Execute runs the tree command.
func (c *treeCommand) Execute(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("unexpected arguments: %v", args)
	}

	params, err := c.app.params()
	if err != nil {
		return err
	}
	tree, err := c.build()
	if err != nil {
		return err
	}

	root := tree.MerkleRoot()
	addr, err := address.NewAddressP2MR(root[:], params)
	if err != nil {
		return err
	}

	out := treeOutput{
		Network:      params.Name,
		MerkleRoot:   hex.EncodeToString(root[:]),
		ScriptPubKey: hex.EncodeToString(tree.PkScript()),
		Address:      addr.EncodeAddress(),
		Leaves:       make([]treeLeafOutput, len(tree.LeafProofs)),
	}
	for i, proof := range tree.LeafProofs {
		leafHash := proof.TapHash()
		out.Leaves[i] = treeLeafOutput{
			Script:      hex.EncodeToString(proof.Script),
			LeafVersion: uint8(proof.LeafVersion),
			LeafHash:    hex.EncodeToString(leafHash[:]),
			Depth:       proof.ControlBlock.Depth(),
			ControlBlock: hex.EncodeToString(
				proof.ControlBlock.ToBytes(),
			),
		}
	}

	if len(tree.LeafProofs) == 1 {
		_, _ = fmt.Fprintln(c.app.stderr, "WARNING: a single-leaf "+
			"(depth-zero) tree: anyone can spend coins sent to "+
			"this address.")
	}
	if !p2mrActive(params) {
		_, _ = fmt.Fprintf(c.app.stderr, "WARNING: P2MR is not active "+
			"on %s: anyone can spend coins sent to this address.\n",
			params.Name)
	}

	return writeJSON(c.app, out)
}

// writeJSON prints v as indented JSON.
func writeJSON(a *app, v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")

	return enc.Encode(v)
}
