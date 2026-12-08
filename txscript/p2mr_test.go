// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"testing"
	"testing/quick"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestPayToMerkleRootScriptInvalid checks that PayToMerkleRootScript only
// accepts a 32-byte Merkle root.
func TestPayToMerkleRootScriptInvalid(t *testing.T) {
	t.Parallel()

	for _, size := range []int{0, 1, 20, 31, 33, 64} {
		script, err := PayToMerkleRootScript(make([]byte, size))
		require.Nil(t, script)
		require.True(t, IsErrorCode(err, ErrInvalidMerkleRootLen),
			"size %d: %v", size, err)
	}
}

// TestP2MRScriptRoundTrip checks, for random Merkle roots, that every way of
// building and reading a P2MR output script agrees: the script builder, the
// address, script classification and address extraction, and PkScript.
func TestP2MRScriptRoundTrip(t *testing.T) {
	t.Parallel()

	roundTrip := func(merkleRoot [32]byte) bool {
		script, err := PayToMerkleRootScript(merkleRoot[:])
		if err != nil {
			t.Logf("PayToMerkleRootScript: %v", err)
			return false
		}

		want := append([]byte{OP_2, OP_DATA_32}, merkleRoot[:]...)
		if !bytes.Equal(script, want) {
			t.Logf("script %x, want %x", script, want)
			return false
		}

		if !IsPayToMerkleRoot(script) || !IsWitnessProgram(script) ||
			IsPayToTaproot(script) ||
			GetScriptClass(script) != WitnessV2P2MRTy {

			t.Logf("script %x misclassified as %v", script,
				GetScriptClass(script))
			return false
		}

		version, program, err := ExtractWitnessProgramInfo(script)
		if err != nil || version != P2MRWitnessVersion ||
			!bytes.Equal(program, merkleRoot[:]) {

			t.Logf("witness program info: %v %x %v", version,
				program, err)
			return false
		}

		for _, net := range []*chaincfg.Params{
			&chaincfg.MainNetParams, &chaincfg.TestNet3Params,
			&chaincfg.RegressionNetParams, &chaincfg.SimNetParams,
		} {
			addr, err := address.NewAddressP2MR(merkleRoot[:], net)
			if err != nil {
				t.Logf("NewAddressP2MR: %v", err)
				return false
			}

			addrScript, err := PayToAddrScript(addr)
			if err != nil || !bytes.Equal(addrScript, script) {
				t.Logf("PayToAddrScript: %x %v", addrScript, err)
				return false
			}

			class, addrs, reqSigs, err := ExtractPkScriptAddrs(
				script, net,
			)
			if err != nil || class != WitnessV2P2MRTy ||
				reqSigs != 1 || len(addrs) != 1 ||
				addrs[0].EncodeAddress() != addr.EncodeAddress() {

				t.Logf("ExtractPkScriptAddrs: %v %v %v %v",
					class, addrs, reqSigs, err)
				return false
			}
		}

		pkScript, err := ParsePkScript(script)
		if err != nil || pkScript.Class() != WitnessV2P2MRTy ||
			!bytes.Equal(pkScript.Script(), script) {

			t.Logf("ParsePkScript: %v %v", pkScript, err)
			return false
		}

		return true
	}

	require.NoError(t, quick.Check(roundTrip, nil))
}

// TestP2MRScriptNotSpendableByKey checks that a P2MR output script is not
// classified as any of the key-spendable output types, whatever its Merkle
// root. Unlike P2TR, a P2MR output has no key path.
func TestP2MRScriptNotSpendableByKey(t *testing.T) {
	t.Parallel()

	// Use a Merkle root that is a valid x-only public key, so that the
	// same 32 bytes after OP_1 would be a valid P2TR output.
	key := hexToBytes("d6889cb081036e0faefa3a35157ad71086b123b2b144b6" +
		"49798b494c300a961d")

	p2mr, err := PayToMerkleRootScript(key)
	require.NoError(t, err)
	require.Equal(t, WitnessV2P2MRTy, GetScriptClass(p2mr))
	require.False(t, IsPayToTaproot(p2mr))

	p2tr := append([]byte{OP_1, OP_DATA_32}, key...)
	require.Equal(t, WitnessV1TaprootTy, GetScriptClass(p2tr))
	require.False(t, IsPayToMerkleRoot(p2tr))
}

// p2mrTestSpend runs the input of a one-input transaction spending the
// given P2MR output script with the given witness.
func p2mrTestSpend(pkScript []byte, witness wire.TxWitness,
	flags ScriptFlags) error {

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{Witness: witness})
	tx.AddTxOut(&wire.TxOut{Value: 1, PkScript: pkScript})

	const amt = 1000
	prevOuts := NewCannedPrevOutputFetcher(pkScript, amt)
	vm, err := NewEngine(
		pkScript, tx, 0, flags, nil, NewTxSigHashes(tx, prevOuts), amt,
		prevOuts,
	)
	if err != nil {
		return err
	}

	return vm.Execute()
}

// p2mrTestConsensusFlags are the consensus script flags of a block after the
// taproot activation, without any P2MR rules.
const p2mrTestConsensusFlags = ScriptBip16 | ScriptVerifyDERSignatures |
	ScriptVerifyCheckLockTimeVerify | ScriptVerifyCheckSequenceVerify |
	ScriptVerifyWitness | ScriptStrictMultiSig | ScriptVerifyTaproot

// TestP2MRSpendWithoutP2MRRules pins how a P2MR output is spent while
// ScriptVerifyP2MR is not set, before the P2MR deployment is active: like
// every other unknown witness program, it is valid by consensus whatever the
// witness, and the standard verify flags without ScriptVerifyP2MR (what the
// mempool uses before activation) reject it as an upgradeable witness
// program.
func TestP2MRSpendWithoutP2MRRules(t *testing.T) {
	t.Parallel()

	// The Merkle root of BIP-360 vector p2mr_single_leaf_script_tree.
	pkScript, err := PayToMerkleRootScript(hexToBytes(
		"c525714a7f49c28aedbbba78c005931a81c234b2f6c99a73e4d06082adc8bf2b",
	))
	require.NoError(t, err)

	for _, witness := range []wire.TxWitness{
		{},
		{{0x01}},
		// A leaf script and a control block that do not commit to
		// the witness program.
		{{OP_TRUE}, {0xc1}},
	} {
		err := p2mrTestSpend(pkScript, witness, p2mrTestConsensusFlags)
		require.NoError(t, err, "witness %x", witness)

		err = p2mrTestSpend(
			pkScript, witness, StandardVerifyFlags&^ScriptVerifyP2MR,
		)
		require.True(t, IsErrorCode(
			err, ErrDiscourageUpgradableWitnessProgram,
		), "witness %x: %v", witness, err)
	}
}

// TestP2MRFalseMerkleRoot pins an edge case that BIP-360 does not mention.
// The output script's pushes are evaluated before the witness program is
// looked at, and the top push must be true, as in Bitcoin Core's
// VerifyScript. A P2MR output whose 32-byte Merkle root is false as a stack
// item (all zero bytes, or zero bytes ending in 0x80, negative zero) is
// therefore unspendable, whatever the witness. A hash output takes one of
// these two values with probability 2^-255.
func TestP2MRFalseMerkleRoot(t *testing.T) {
	t.Parallel()

	negativeZero := make([]byte, 32)
	negativeZero[31] = 0x80

	for _, root := range [][]byte{make([]byte, 32), negativeZero} {
		pkScript, err := PayToMerkleRootScript(root)
		require.NoError(t, err)

		// Before and after the P2MR rules are enforced. With them,
		// the false program is reported before any witness check.
		witness := wire.TxWitness{{OP_TRUE}, {0xc1}}
		for _, flags := range []ScriptFlags{
			p2mrTestConsensusFlags,
			p2mrTestConsensusFlags | ScriptVerifyP2MR,
		} {
			err = p2mrTestSpend(pkScript, witness, flags)
			require.True(t, IsErrorCode(err, ErrEvalFalse),
				"root %x: %v", root, err)
		}

		// Policy rejects the spend too, earlier, as an upgradeable
		// witness program.
		err = p2mrTestSpend(pkScript, witness, StandardVerifyFlags)
		require.Error(t, err, "root %x", root)
	}
}

// TestP2MRTxSigHashes checks that NewTxSigHashes computes the BIP 341
// midstate for a transaction whose only inputs spend P2MR outputs, since P2MR
// signatures commit to the amounts and scripts of all spent outputs.
func TestP2MRTxSigHashes(t *testing.T) {
	t.Parallel()

	pkScript, err := PayToMerkleRootScript(hexToBytes(
		"c525714a7f49c28aedbbba78c005931a81c234b2f6c99a73e4d06082adc8bf2b",
	))
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: 0}})
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: 1}})
	tx.AddTxOut(&wire.TxOut{Value: 1, PkScript: pkScript})

	prevOuts := NewMultiPrevOutFetcher(nil)
	prevOuts.AddPrevOut(
		wire.OutPoint{Index: 0}, &wire.TxOut{Value: 10, PkScript: pkScript},
	)
	prevOuts.AddPrevOut(
		wire.OutPoint{Index: 1}, &wire.TxOut{Value: 20, PkScript: pkScript},
	)

	sigHashes := NewTxSigHashes(tx, prevOuts)
	require.Equal(t, calcHashInputAmounts(tx, prevOuts),
		sigHashes.HashInputAmountsV1)
	require.Equal(t, calcHashInputScripts(tx, prevOuts),
		sigHashes.HashInputScriptsV1)
	require.NotEqual(t, chainhash.Hash{}, sigHashes.HashInputAmountsV1)
}
