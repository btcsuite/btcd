// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// runTool runs the tool with the given arguments and standard input, and
// returns its standard output and standard error.
func runTool(args []string, stdin string) (string, string, error) {
	var stdout, stderr bytes.Buffer
	err := run(args, strings.NewReader(stdin), &stdout, &stderr)

	return stdout.String(), stderr.String(), err
}

// TestTreeConstructionVectors runs the tree command on every official
// BIP-360 construction vector and checks its output against the vector.
func TestTreeConstructionVectors(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"p2mr_construction.json", "p2mr_pqc_construction.json",
	} {
		raw, err := os.ReadFile(filepath.Join(
			"..", "..", "txscript", "data", "bip360", name,
		))
		require.NoError(t, err)

		var file struct {
			TestVectors []struct {
				ID    string `json:"id"`
				Given struct {
					ScriptTree json.RawMessage `json:"scriptTree"`
				} `json:"given"`
				Intermediary struct {
					LeafHashes []string `json:"leafHashes"`
					MerkleRoot *string  `json:"merkleRoot"`
				} `json:"intermediary"`
				Expected struct {
					ScriptPubKey  *string  `json:"scriptPubKey"`
					Address       *string  `json:"bip350Address"`
					ControlBlocks []string `json:"scriptPathControlBlocks"`
					Error         *string  `json:"error"`
				} `json:"expected"`
			} `json:"test_vectors"`
		}
		require.NoError(t, json.Unmarshal(raw, &file))
		require.NotEmpty(t, file.TestVectors)

		for _, v := range file.TestVectors {
			args := []string{
				"--mainnet", "tree",
				"--tree=" + string(v.Given.ScriptTree),
			}

			if v.Expected.Error != nil {
				_, _, err := runTool(args, "")
				require.Error(t, err, v.ID)
				continue
			}

			if len(v.Intermediary.LeafHashes) == 1 {
				_, _, err := runTool(args, "")
				require.ErrorContains(t, err, "single-leaf", v.ID)

				args = append(args, "--allow-depth-zero")
			}

			stdout, stderr, err := runTool(args, "")
			require.NoError(t, err, v.ID)
			require.Contains(t, stderr, "not active on mainnet")

			var out treeOutput
			require.NoError(t, json.Unmarshal([]byte(stdout), &out))
			require.Equal(t, "mainnet", out.Network)
			require.Equal(t, *v.Intermediary.MerkleRoot, out.MerkleRoot,
				v.ID)
			require.Equal(t, *v.Expected.ScriptPubKey, out.ScriptPubKey,
				v.ID)
			require.Equal(t, *v.Expected.Address, out.Address, v.ID)

			require.Len(t, out.Leaves, len(v.Intermediary.LeafHashes))
			for i, leaf := range out.Leaves {
				require.Equal(t, v.Intermediary.LeafHashes[i],
					leaf.LeafHash, v.ID)
				require.Equal(t, v.Expected.ControlBlocks[i],
					leaf.ControlBlock, v.ID)
			}
		}
	}
}

// TestTreeLeaves checks the tree command with a list of leaves on regtest,
// where P2MR is active and no warning is printed.
func TestTreeLeaves(t *testing.T) {
	t.Parallel()

	stdout, stderr, err := runTool(
		[]string{"tree", "--leaf=51", "--leaf=52", "--leaf=53"}, "",
	)
	require.NoError(t, err)
	require.Empty(t, stderr)

	var out treeOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	require.Equal(t, "regtest", out.Network)
	require.True(t, strings.HasPrefix(out.Address, "bcrt1z"), out.Address)

	tree, err := txscript.AssembleP2MRScriptTree([]txscript.TapLeaf{
		txscript.NewBaseTapLeaf([]byte{txscript.OP_1}),
		txscript.NewBaseTapLeaf([]byte{txscript.OP_2}),
		txscript.NewBaseTapLeaf([]byte{txscript.OP_3}),
	})
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(tree.PkScript()), out.ScriptPubKey)

	require.Len(t, out.Leaves, 3)
	for i, leaf := range out.Leaves {
		require.Equal(t, hex.EncodeToString(
			tree.LeafProofs[i].ControlBlock.ToBytes(),
		), leaf.ControlBlock)
	}
}

// TestToolErrors checks the command lines the tool refuses.
func TestToolErrors(t *testing.T) {
	t.Parallel()

	spend := []string{
		"spend", "--leaf=5187", "--leaf=52", "--leafindex=0",
		"--prevout=" + strings.Repeat("11", 32) + ":0",
		"--amount=1000", "--fee=100",
		"--to=bcrt1zvjt0qaul8zu8zqfmuu0w0hxw3lxucq40cnrg3t93t879mchm540qura84m",
	}
	with := func(extra ...string) []string {
		return append(append([]string(nil), spend...), extra...)
	}

	_, _, err := runTool(with("--push=01"), "")
	require.NoError(t, err)

	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"no tree", []string{"tree"}, "--tree or --leaf"},
		{
			"tree and leaves",
			[]string{"tree", "--leaf=51", "--tree={\"script\":\"51\"}"},
			"not both",
		},
		{
			"two networks",
			[]string{"--mainnet", "--simnet", "tree", "--leaf=51"},
			"at most one network",
		},
		{"bad leaf hex", []string{"tree", "--leaf=5", "--leaf=51"}, "leaf 0"},
		{
			"ternary branch",
			[]string{"tree", `--tree=[{"script":"51"},{"script":"52"},{"script":"53"}]`},
			"3 children",
		},
		{
			"leaf without script",
			[]string{"tree", `--tree=[{"script":"51"},{"leafVersion":192}]`},
			"no script",
		},
		{
			"odd leaf version",
			[]string{"tree", `--tree=[{"script":"51"},{"script":"51","leafVersion":193}]`},
			"odd",
		},
		{"sign and push", with("--sign", "--push=01"), "exactly one"},
		{"neither sign nor push", with(), "exactly one"},
		{"leaf index", with("--push=01", "--leafindex=2"), "out of range"},
		{"fee", with("--push=01", "--fee=1000"), "fee"},
		{"prevout", with("--push=01", "--prevout=00:0"), "prevout"},
		{
			"wrong network address",
			with("--push=01", "--to=bc1zvjt0qaul8zu8zqfmuu0w0hxw3lxucq40cnrg3t93t879mchm540qxjpw6w"),
			"to address",
		},
		{"failing spend", with("--push=00"), "does not verify"},
		{"no key", with("--sign"), "standard input"},
		{"bad key", with("--sign"), "private key"},
	} {
		stdin := ""
		if test.name == "bad key" {
			stdin = "not a key\n"
		}

		_, _, err := runTool(test.args, stdin)
		require.ErrorContains(t, err, test.want, test.name)
	}
}

// TestSpendSign builds and signs a spend through a key leaf, then checks it
// independently with the script engine. A key for another network is refused.
func TestSpendSign(t *testing.T) {
	t.Parallel()

	params := &chaincfg.RegressionNetParams
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	wif, err := btcutil.NewWIF(privKey, params, true)
	require.NoError(t, err)

	keyLeaf := append(append(
		[]byte{txscript.OP_DATA_32},
		schnorr.SerializePubKey(privKey.PubKey())...),
		txscript.OP_CHECKSIG,
	)
	treeArg := `--tree=[{"script":"6a"},[{"script":"51"},{"script":"` +
		hex.EncodeToString(keyLeaf) + `"}]]`

	stdout, _, err := runTool([]string{"tree", treeArg}, "")
	require.NoError(t, err)
	var tree treeOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &tree))
	require.Equal(t, 2, tree.Leaves[2].Depth)

	const amount = 50_000
	args := []string{
		"spend", treeArg, "--leafindex=2", "--sign",
		"--prevout=" + strings.Repeat("ab", 32) + ":3",
		"--amount=50000", "--fee=500", "--to=" + tree.Address,
	}
	stdout, _, err = runTool(args, wif.String()+"\n")
	require.NoError(t, err)

	var out spendOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	rawTx, err := hex.DecodeString(out.Hex)
	require.NoError(t, err)
	tx := wire.NewMsgTx(2)
	require.NoError(t, tx.Deserialize(bytes.NewReader(rawTx)))
	require.Equal(t, out.TxID, tx.TxHash().String())

	require.Len(t, tx.TxIn, 1)
	require.Equal(t, uint32(3), tx.TxIn[0].PreviousOutPoint.Index)
	require.Len(t, tx.TxIn[0].Witness, 3)
	require.Equal(t, keyLeaf, []byte(tx.TxIn[0].Witness[1]))
	require.Equal(t, tree.Leaves[2].ControlBlock,
		hex.EncodeToString(tx.TxIn[0].Witness[2]))
	require.Equal(t, int64(amount-500), tx.TxOut[0].Value)

	pkScript, err := hex.DecodeString(tree.ScriptPubKey)
	require.NoError(t, err)
	prevOuts := txscript.NewCannedPrevOutputFetcher(pkScript, amount)
	vm, err := txscript.NewEngine(
		pkScript, tx, 0, txscript.StandardVerifyFlags, nil,
		txscript.NewTxSigHashes(tx, prevOuts), amount, prevOuts,
	)
	require.NoError(t, err)
	require.NoError(t, vm.Execute())

	// Signing through a leaf that is not this key's fails the check.
	args[2] = "--leafindex=1"
	_, _, err = runTool(args, wif.String()+"\n")
	require.Error(t, err)

	// A mainnet key is refused on regtest.
	mainWIF, err := btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)
	require.NoError(t, err)
	args[2] = "--leafindex=2"
	_, _, err = runTool(args, mainWIF.String()+"\n")
	require.ErrorContains(t, err, "not for regtest")
}

// FuzzTreeJSON checks that the tree command never panics on any --tree
// argument, and that whatever it accepts is a tree whose every printed
// control block proves its leaf against the printed root.
func FuzzTreeJSON(f *testing.F) {
	f.Add(`null`)
	f.Add(`{"script":"51"}`)
	f.Add(`[{"script":"51"},{"script":"52","leafVersion":250}]`)
	f.Add(`[{"script":"51"},[{"script":"52"},{"script":"53"}]]`)
	f.Add(`[{"script":"51"},{"script":"52"},{"script":"53"}]`)
	f.Add(`[{"script":""},{"script":"52","leafVersion":193}]`)
	f.Add(strings.Repeat(`[{"script":"51"},`, 130) + `{"script":"52"}` +
		strings.Repeat(`]`, 130))

	f.Fuzz(func(t *testing.T, treeJSON string) {
		stdout, _, err := runTool([]string{
			"--mainnet", "tree", "--allow-depth-zero",
			"--tree=" + treeJSON,
		}, "")
		if err != nil {
			return
		}

		var out treeOutput
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("bad output %q: %v", stdout, err)
		}
		root, err := hex.DecodeString(out.MerkleRoot)
		if err != nil || len(out.Leaves) == 0 {
			t.Fatalf("bad output %q", stdout)
		}
		for _, leaf := range out.Leaves {
			script, _ := hex.DecodeString(leaf.Script)
			rawCB, _ := hex.DecodeString(leaf.ControlBlock)
			cb, err := txscript.ParseP2MRControlBlock(rawCB)
			if err != nil {
				t.Fatalf("leaf %+v: %v", leaf, err)
			}
			err = txscript.VerifyP2MRLeafCommitment(cb, root, script)
			if err != nil {
				t.Fatalf("leaf %+v: %v", leaf, err)
			}
		}
	})
}
