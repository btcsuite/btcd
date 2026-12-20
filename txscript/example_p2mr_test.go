// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript_test

import (
	"encoding/hex"
	"fmt"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// This example demonstrates building a BIP-360 pay-to-merkle-root (P2MR)
// output with two spending paths, and signing a transaction that spends it
// through one of them.
func ExampleAssembleP2MRScriptTree() {
	// Ordinarily the keys would come from a wallet, but for this example
	// just hard code them.
	keys := make([]*btcec.PrivateKey, 2)
	for i, keyHex := range []string{
		"22a47fa09a223f2aa079edf85a7c2d4f8720ee63e502ee2869afab7de234b80c",
		"6b2a62b29b2b3f1c4e1fc2bed1c1b1a6d1a0b2c3d4e5f60718293a4b5c6d7e8f",
	} {
		keyBytes, err := hex.DecodeString(keyHex)
		if err != nil {
			fmt.Println(err)
			return
		}
		keys[i], _ = btcec.PrivKeyFromBytes(keyBytes)
	}

	// Each spending path is a tapscript leaf: here, "<key> OP_CHECKSIG"
	// for each key. A P2MR output has no key path, so a single-key wallet
	// uses such a leaf. btcd's relay policy refuses spends through a
	// tree of a single leaf, so AssembleP2MRScriptTree refuses one unless
	// it is given txscript.WithP2MRDepthZero().
	leaves := make([]txscript.TapLeaf, len(keys))
	for i, key := range keys {
		script, err := txscript.NewScriptBuilder().
			AddData(schnorr.SerializePubKey(key.PubKey())).
			AddOp(txscript.OP_CHECKSIG).
			Script()
		if err != nil {
			fmt.Println(err)
			return
		}
		leaves[i] = txscript.NewBaseTapLeaf(script)
	}
	tree, err := txscript.AssembleP2MRScriptTree(leaves)
	if err != nil {
		fmt.Println(err)
		return
	}

	// The output commits to the Merkle root of the tree.
	root := tree.MerkleRoot()
	addr, err := address.NewAddressP2MR(root[:], &chaincfg.RegressionNetParams)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("Address:", addr.EncodeAddress())
	fmt.Printf("Control block of leaf 0: %x\n",
		tree.LeafProofs[0].ControlBlock.ToBytes())

	// For this example, the output being spent is a fake one of 1 BTC.
	pkScript := tree.PkScript()
	prevOut := wire.OutPoint{Hash: chainhash.Hash{0x01}}
	const amt = 100_000_000
	prevOuts := txscript.NewCannedPrevOutputFetcher(pkScript, amt)

	spendTx := wire.NewMsgTx(2)
	spendTx.AddTxIn(wire.NewTxIn(&prevOut, nil, nil))
	spendTx.AddTxOut(wire.NewTxOut(amt-1_000, pkScript))

	// Spend through leaf 0, with the first key. The witness is the
	// signature, the leaf script and the control block.
	sigHashes := txscript.NewTxSigHashes(spendTx, prevOuts)
	witness, err := txscript.P2MRWitnessSignature(
		spendTx, sigHashes, 0, amt, pkScript, &tree.LeafProofs[0],
		txscript.SigHashDefault, keys[0],
	)
	if err != nil {
		fmt.Println(err)
		return
	}
	spendTx.TxIn[0].Witness = witness
	fmt.Println("Witness elements:", len(witness))

	// Prove that the transaction has been validly signed by executing the
	// script pair.
	vm, err := txscript.NewEngine(
		pkScript, spendTx, 0, txscript.StandardVerifyFlags, nil,
		sigHashes, amt, prevOuts,
	)
	if err != nil {
		fmt.Println(err)
		return
	}
	if err := vm.Execute(); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("Transaction successfully signed")

	// Output:
	// Address: bcrt1zfy8rcrw8g87ckdmhq5ak889ssjyfmkj0ex08tp53dgff36selt2q4zwhag
	// Control block of leaf 0: c13c6f00c9140c05d9b56d222f4cd96e59037e445bf5bda41311485b2385995048
	// Witness elements: 3
	// Transaction successfully signed
}
