// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// This file is ignored during the regular tests due to the following build tag.
//go:build rpctest
// +build rpctest

package integration

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// p2mrFunding is a confirmed P2MR output the test can spend.
type p2mrFunding struct {
	outpoint wire.OutPoint
	txOut    *wire.TxOut
}

// fundP2MR pays amt to pkScript from the harness wallet and confirms it.
func fundP2MR(t *testing.T, h *rpctest.Harness, pkScript []byte,
	amt int64) p2mrFunding {

	t.Helper()

	txOut := wire.NewTxOut(amt, pkScript)
	txid, err := h.SendOutputs([]*wire.TxOut{txOut}, 10)
	require.NoError(t, err)

	tx, err := h.Client.GetRawTransaction(txid)
	require.NoError(t, err)

	_, err = h.Client.Generate(1)
	require.NoError(t, err)

	for i, out := range tx.MsgTx().TxOut {
		if bytes.Equal(out.PkScript, pkScript) {
			return p2mrFunding{
				outpoint: *wire.NewOutPoint(txid, uint32(i)),
				txOut:    txOut,
			}
		}
	}
	t.Fatalf("funding tx %v has no P2MR output", txid)

	return p2mrFunding{}
}

// p2mrSpendTx returns an unsigned transaction spending f to the harness.
func p2mrSpendTx(t *testing.T, h *rpctest.Harness, f p2mrFunding) *wire.MsgTx {
	t.Helper()

	addr, err := h.NewAddress()
	require.NoError(t, err)
	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&f.outpoint, nil, nil))
	tx.AddTxOut(wire.NewTxOut(f.txOut.Value-1000, pkScript))

	return tx
}

// requireMined checks that the next block the node mines contains txid.
func requireMined(t *testing.T, h *rpctest.Harness, txid *chainhash.Hash) {
	t.Helper()

	hashes, err := h.Client.Generate(1)
	require.NoError(t, err)
	block, err := h.Client.GetBlock(hashes[0])
	require.NoError(t, err)

	for _, tx := range block.Transactions {
		if tx.TxHash() == *txid {
			return
		}
	}
	t.Fatalf("tx %v not mined", txid)
}

// TestP2MR creates and spends BIP-360 P2MR outputs on a node where the P2MR
// deployment is active (simnet), through the mempool and in blocks.
func TestP2MR(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("Skipping P2MR integration test in short mode")
	}

	// Run standardness checks, so that the mempool applies policy.
	harness, err := rpctest.New(
		&chaincfg.SimNetParams, nil, []string{"--rejectnonstd"}, "",
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, harness.TearDown())
	})
	require.NoError(t, harness.SetUp(true, 25))

	// P2MR is always active on simnet, but witness programs, P2MR's
	// included, are only validated once segwit is: before that, blocks
	// may carry witness data that no rule checks. Segwit activates on
	// simnet by miner signalling, so mine until it does.
	info, err := harness.Client.GetBlockChainInfo()
	require.NoError(t, err)
	require.Equal(t, "active", info.SoftForks.Bip9SoftForks["p2mr"].Status)
	for info.SoftForks.Bip9SoftForks["segwit"].Status != "active" {
		require.Less(t, info.Blocks, int32(1000))
		_, err = harness.Client.Generate(
			uint32(chaincfg.SimNetParams.MinerConfirmationWindow),
		)
		require.NoError(t, err)
		info, err = harness.Client.GetBlockChainInfo()
		require.NoError(t, err)
	}

	// A two-leaf tree: a key-signature leaf and a leaf that cannot be
	// satisfied.
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	sigLeaf := txscript.NewBaseTapLeaf(append(append(
		[]byte{txscript.OP_DATA_32},
		schnorr.SerializePubKey(privKey.PubKey())...),
		txscript.OP_CHECKSIG,
	))
	otherLeaf := txscript.NewBaseTapLeaf([]byte{txscript.OP_RETURN})
	root := txscript.NewTapBranch(sigLeaf, otherLeaf).TapHash()
	pkScript, err := txscript.PayToMerkleRootScript(root[:])
	require.NoError(t, err)

	otherHash := otherLeaf.TapHash()
	cb := (&txscript.P2MRControlBlock{
		LeafVersion:    txscript.BaseLeafVersion,
		InclusionProof: otherHash[:],
	}).ToBytes()

	sign := func(tx *wire.MsgTx, f p2mrFunding) []byte {
		prevOuts := txscript.NewCannedPrevOutputFetcher(
			f.txOut.PkScript, f.txOut.Value,
		)
		sig, err := txscript.RawTxInTapscriptSignature(
			tx, txscript.NewTxSigHashes(tx, prevOuts), 0,
			f.txOut.Value, f.txOut.PkScript, sigLeaf,
			txscript.SigHashDefault, privKey,
		)
		require.NoError(t, err)

		return sig
	}

	t.Run("signed spend relayed and mined", func(t *testing.T) {
		f := fundP2MR(t, harness, pkScript, 100_000)
		tx := p2mrSpendTx(t, harness, f)
		tx.TxIn[0].Witness = wire.TxWitness{
			sign(tx, f), sigLeaf.Script, cb,
		}

		txid, err := harness.Client.SendRawTransaction(tx, true)
		require.NoError(t, err)
		requireMined(t, harness, txid)
	})

	t.Run("wrong control byte parity rejected", func(t *testing.T) {
		f := fundP2MR(t, harness, pkScript, 100_000)
		tx := p2mrSpendTx(t, harness, f)
		badCB := append([]byte{cb[0] &^ 1}, cb[1:]...)
		tx.TxIn[0].Witness = wire.TxWitness{
			sign(tx, f), sigLeaf.Script, badCB,
		}

		_, err := harness.Client.SendRawTransaction(tx, true)
		require.Error(t, err)

		// Nor is it valid in a block.
		_, err = harness.GenerateAndSubmitBlock(
			[]*btcutil.Tx{btcutil.NewTx(tx)}, -1, time.Time{},
		)
		require.Error(t, err)
	})

	t.Run("depth zero valid but not standard", func(t *testing.T) {
		leaf := txscript.NewBaseTapLeaf([]byte{txscript.OP_TRUE})
		leafHash := leaf.TapHash()
		depthZero, err := txscript.PayToMerkleRootScript(leafHash[:])
		require.NoError(t, err)

		f := fundP2MR(t, harness, depthZero, 100_000)
		tx := p2mrSpendTx(t, harness, f)
		tx.TxIn[0].Witness = wire.TxWitness{leaf.Script, {0xc1}}

		_, err = harness.Client.SendRawTransaction(tx, true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "depth-zero script tree")

		// A block may include it.
		block, err := harness.GenerateAndSubmitBlock(
			[]*btcutil.Tx{btcutil.NewTx(tx)}, -1, time.Time{},
		)
		require.NoError(t, err)
		require.Len(t, block.Transactions(), 2)
	})

	t.Run("wallet helpers spend two inputs", func(t *testing.T) {
		// A five-leaf tree with two key leaves, built and signed with
		// the txscript P2MR helpers. Each input spends through a
		// different key leaf.
		keys := make([]*btcec.PrivateKey, 2)
		leaves := []txscript.TapLeaf{
			txscript.NewBaseTapLeaf([]byte{txscript.OP_RETURN}),
			{}, // keys[0]
			txscript.NewBaseTapLeaf([]byte{
				txscript.OP_RETURN, txscript.OP_1,
			}),
			txscript.NewBaseTapLeaf([]byte{
				txscript.OP_RETURN, txscript.OP_2,
			}),
			{}, // keys[1]
		}
		keyLeaf := []int{1, 4}
		for i := range keys {
			keys[i], err = btcec.NewPrivateKey()
			require.NoError(t, err)
			leaves[keyLeaf[i]] = txscript.NewBaseTapLeaf(append(append(
				[]byte{txscript.OP_DATA_32},
				schnorr.SerializePubKey(keys[i].PubKey())...),
				txscript.OP_CHECKSIG,
			))
		}
		tree, err := txscript.AssembleP2MRScriptTree(leaves)
		require.NoError(t, err)

		funds := []p2mrFunding{
			fundP2MR(t, harness, tree.PkScript(), 60_000),
			fundP2MR(t, harness, tree.PkScript(), 80_000),
		}
		tx := p2mrSpendTx(t, harness, funds[0])
		tx.AddTxIn(wire.NewTxIn(&funds[1].outpoint, nil, nil))
		tx.TxOut[0].Value += funds[1].txOut.Value

		prevOuts := txscript.NewMultiPrevOutFetcher(nil)
		for _, f := range funds {
			prevOuts.AddPrevOut(f.outpoint, f.txOut)
		}
		sigHashes := txscript.NewTxSigHashes(tx, prevOuts)
		for i, f := range funds {
			tx.TxIn[i].Witness, err = txscript.P2MRWitnessSignature(
				tx, sigHashes, i, f.txOut.Value, f.txOut.PkScript,
				&tree.LeafProofs[keyLeaf[i]],
				txscript.SigHashDefault, keys[i],
			)
			require.NoError(t, err)
		}

		txid, err := harness.Client.SendRawTransaction(tx, true)
		require.NoError(t, err)
		requireMined(t, harness, txid)
	})
}
