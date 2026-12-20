// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// p2mrTestTree is a two-leaf P2MR script tree with the leaf under test on the
// left, so that spends of it are at depth one and execute the leaf script.
type p2mrTestTree struct {
	leaf     TapLeaf
	pkScript []byte
	cb       []byte
}

// newP2MRTestTree builds a two-leaf tree holding the given leaf and an
// unrelated sibling.
func newP2MRTestTree(t *testing.T, leaf TapLeaf) p2mrTestTree {
	t.Helper()

	sibling := NewBaseTapLeaf([]byte{OP_RETURN})
	root := NewTapBranch(leaf, sibling).TapHash()
	pkScript, err := PayToMerkleRootScript(root[:])
	require.NoError(t, err)

	siblingHash := sibling.TapHash()
	cb := P2MRControlBlock{
		LeafVersion:    leaf.LeafVersion,
		InclusionProof: siblingHash[:],
	}

	return p2mrTestTree{leaf: leaf, pkScript: pkScript, cb: cb.ToBytes()}
}

// witness returns the witness that spends the tree's leaf with the given
// initial stack.
func (tr p2mrTestTree) witness(stack ...[]byte) wire.TxWitness {
	return append(wire.TxWitness(stack), tr.leaf.Script, tr.cb)
}

// TestP2MRMinimalIf is a regression test for tapscript rules keyed on witness
// version 1: in a P2MR leaf, as in any tapscript, the OP_IF argument must be
// exactly empty or 0x01, even without ScriptVerifyMinimalIf.
func TestP2MRMinimalIf(t *testing.T) {
	t.Parallel()

	tr := newP2MRTestTree(t, NewBaseTapLeaf([]byte{
		OP_IF, OP_TRUE, OP_ELSE, OP_TRUE, OP_ENDIF,
	}))
	require.False(t, p2mrVectorConsensusFlags&ScriptVerifyMinimalIf != 0)

	err := p2mrTestSpend(
		tr.pkScript, tr.witness([]byte{0x01}), p2mrVectorConsensusFlags,
	)
	require.NoError(t, err)

	err = p2mrTestSpend(
		tr.pkScript, tr.witness([]byte{0x02}), p2mrVectorConsensusFlags,
	)
	require.True(t, IsErrorCode(err, ErrMinimalIf), "%v", err)
}

// TestP2MRStackLimits checks that the BIP 342 limits on the initial stack
// apply to a P2MR leaf, including one in a depth-zero tree, which BIP-360
// 0.13.0 executes like any other.
func TestP2MRStackLimits(t *testing.T) {
	t.Parallel()

	// An executed leaf: 1001 initial stack elements are too many.
	tr := newP2MRTestTree(t, NewBaseTapLeaf([]byte{OP_TRUE}))
	big := make([][]byte, MaxStackSize+1)
	for i := range big {
		big[i] = []byte{}
	}
	err := p2mrTestSpend(
		tr.pkScript, tr.witness(big...), p2mrVectorConsensusFlags,
	)
	require.True(t, IsErrorCode(err, ErrStackOverflow), "%v", err)

	// An element over 520 bytes is too big.
	err = p2mrTestSpend(
		tr.pkScript, tr.witness(make([]byte, MaxScriptElementSize+1)),
		p2mrVectorConsensusFlags,
	)
	require.True(t, IsErrorCode(err, ErrElementTooBig), "%v", err)

	// A depth-zero spend is executed too: the same limits apply, and an
	// OP_RETURN leaf fails.
	depthZero := func(leaf TapLeaf) []byte {
		leafHash := leaf.TapHash()
		pkScript, err := PayToMerkleRootScript(leafHash[:])
		require.NoError(t, err)

		return pkScript
	}
	opTrue := NewBaseTapLeaf([]byte{OP_TRUE})
	witness := append(
		wire.TxWitness(big), opTrue.Script, []byte{0xc1},
	)
	err = p2mrTestSpend(
		depthZero(opTrue), witness, p2mrVectorConsensusFlags,
	)
	require.True(t, IsErrorCode(err, ErrStackOverflow), "%v", err)

	ret := NewBaseTapLeaf([]byte{OP_RETURN})
	err = p2mrTestSpend(
		depthZero(ret), wire.TxWitness{ret.Script, {0xc1}},
		p2mrVectorConsensusFlags,
	)
	require.True(t, IsErrorCode(err, ErrEarlyReturn), "%v", err)

	require.NoError(t, p2mrTestSpend(
		depthZero(opTrue), wire.TxWitness{opTrue.Script, {0xc1}},
		p2mrVectorConsensusFlags,
	))
}

// TestP2MRPolicy checks the policy flags on P2MR spends: depth-zero trees,
// unknown leaf versions and OP_SUCCESS are valid by consensus but not
// standard.
func TestP2MRPolicy(t *testing.T) {
	t.Parallel()

	depthZero := NewBaseTapLeaf([]byte{OP_TRUE})
	depthZeroHash := depthZero.TapHash()
	depthZeroScript, err := PayToMerkleRootScript(depthZeroHash[:])
	require.NoError(t, err)

	unknown := newP2MRTestTree(t, NewTapLeaf(0xc2, []byte{OP_RETURN}))

	// 0x50 is OP_SUCCESS80 in tapscript.
	success := newP2MRTestTree(t, NewBaseTapLeaf([]byte{0x50, OP_RETURN}))

	tests := []struct {
		name     string
		pkScript []byte
		witness  wire.TxWitness
		policy   ErrorCode
	}{{
		name:     "depth zero",
		pkScript: depthZeroScript,
		witness:  wire.TxWitness{depthZero.Script, {0xc1}},
		policy:   ErrDiscourageP2MRDepthZero,
	}, {
		name:     "unknown leaf version",
		pkScript: unknown.pkScript,
		witness:  unknown.witness(),
		policy:   ErrDiscourageUpgradeableTaprootVersion,
	}, {
		name:     "OP_SUCCESS",
		pkScript: success.pkScript,
		witness:  success.witness(),
		policy:   ErrDiscourageOpSuccess,
	}}

	for _, test := range tests {
		err := p2mrTestSpend(
			test.pkScript, test.witness, p2mrVectorConsensusFlags,
		)
		require.NoError(t, err, test.name)

		err = p2mrTestSpend(
			test.pkScript, test.witness, StandardVerifyFlags,
		)
		require.True(t, IsErrorCode(err, test.policy),
			"%s: %v", test.name, err)
	}

	// A depth-one base leaf that runs to true is standard.
	tr := newP2MRTestTree(t, NewBaseTapLeaf([]byte{OP_TRUE}))
	require.NoError(t, p2mrTestSpend(
		tr.pkScript, tr.witness(), StandardVerifyFlags,
	))
}

// TestP2MRNotP2MR checks the witness version 2 spends that the P2MR rules do
// not apply to: a P2SH-wrapped 32-byte program, and native programs of other
// lengths, which stay unencumbered by consensus.
func TestP2MRNotP2MR(t *testing.T) {
	t.Parallel()

	program := bytes.Repeat([]byte{0x01}, 32)
	p2mr, err := PayToMerkleRootScript(program)
	require.NoError(t, err)

	// A P2SH output whose redeem script is the P2MR program.
	p2sh, err := payToScriptHashScript(hash160(p2mr))
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		SignatureScript: append([]byte{byte(len(p2mr))}, p2mr...),
		// A witness that would fail every P2MR check.
		Witness: wire.TxWitness{{0x01}},
	})
	tx.AddTxOut(&wire.TxOut{Value: 1, PkScript: p2mr})
	prevOuts := NewCannedPrevOutputFetcher(p2sh, 1000)
	require.NoError(t, runP2MRVectorInput(
		tx, 0, prevOuts, p2mrVectorConsensusFlags,
	))

	// A native witness version 2 program of 20 bytes.
	v2Short := append(
		[]byte{OP_2, OP_DATA_20}, bytes.Repeat([]byte{0x01}, 20)...,
	)
	require.NoError(t, p2mrTestSpend(
		v2Short, wire.TxWitness{{0x01}}, p2mrVectorConsensusFlags,
	))
}

// TestP2MRDisabledOpcodes checks that the opcodes tapscript disables stay
// disabled in a P2MR leaf.
func TestP2MRDisabledOpcodes(t *testing.T) {
	t.Parallel()

	tr := newP2MRTestTree(t, NewBaseTapLeaf([]byte{
		OP_0, OP_0, OP_0, OP_CHECKMULTISIG,
	}))
	err := p2mrTestSpend(tr.pkScript, tr.witness(), p2mrVectorConsensusFlags)
	require.True(t, IsErrorCode(err, ErrTapscriptCheckMultisig), "%v", err)
}

// TestP2MRSignatures checks signature validation in a P2MR leaf: a valid
// signature for the leaf verifies, one made for another leaf (same key, same
// transaction) does not, and an empty signature makes OP_CHECKSIG false.
func TestP2MRSignatures(t *testing.T) {
	t.Parallel()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	xOnly := schnorr.SerializePubKey(privKey.PubKey())

	checkSig := NewBaseTapLeaf(append(
		append([]byte{OP_DATA_32}, xOnly...), OP_CHECKSIG,
	))
	otherLeaf := NewBaseTapLeaf(append(
		append([]byte{OP_DATA_32}, xOnly...), OP_CHECKSIGVERIFY, OP_TRUE,
	))
	root := NewTapBranch(checkSig, otherLeaf).TapHash()
	pkScript, err := PayToMerkleRootScript(root[:])
	require.NoError(t, err)

	const amt = 50000
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(&wire.TxOut{Value: amt - 1000, PkScript: pkScript})
	prevOuts := NewCannedPrevOutputFetcher(pkScript, amt)
	sigHashes := NewTxSigHashes(tx, prevOuts)

	otherHash := otherLeaf.TapHash()
	cb := (&P2MRControlBlock{
		LeafVersion: BaseLeafVersion, InclusionProof: otherHash[:],
	}).ToBytes()

	sign := func(leaf TapLeaf) []byte {
		sig, err := RawTxInTapscriptSignature(
			tx, sigHashes, 0, amt, pkScript, leaf, SigHashDefault,
			privKey,
		)
		require.NoError(t, err)
		return sig
	}

	tx.TxIn[0].Witness = wire.TxWitness{sign(checkSig), checkSig.Script, cb}
	require.NoError(t, runP2MRVectorInput(
		tx, 0, prevOuts, StandardVerifyFlags,
	))

	// A signature commits to its leaf: one made for the other leaf fails.
	tx.TxIn[0].Witness = wire.TxWitness{
		sign(otherLeaf), checkSig.Script, cb,
	}
	err = runP2MRVectorInput(tx, 0, prevOuts, p2mrVectorConsensusFlags)
	require.True(t, IsErrorCode(err, ErrNullFail), "%v", err)

	// An empty signature makes OP_CHECKSIG push false.
	tx.TxIn[0].Witness = wire.TxWitness{{}, checkSig.Script, cb}
	err = runP2MRVectorInput(tx, 0, prevOuts, p2mrVectorConsensusFlags)
	require.True(t, IsErrorCode(err, ErrEvalFalse), "%v", err)
}

// TestP2MRSigOpBudget checks that the tapscript sig op budget, 50 plus the
// witness size, applies to P2MR leaves.
func TestP2MRSigOpBudget(t *testing.T) {
	t.Parallel()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	xOnly := schnorr.SerializePubKey(privKey.PubKey())

	// Each signature check with a non-empty signature costs 50 units of
	// a budget of 50 plus the witness size. Checking the same signature
	// eight times costs 400, more than the budget of a witness this small.
	const checks = 8
	var script []byte
	for i := 0; i < checks; i++ {
		script = append(script, OP_DUP)
	}
	script = append(script, OP_DATA_32)
	script = append(script, xOnly...)
	for i := 0; i < checks; i++ {
		script = append(script, OP_2DUP, OP_CHECKSIGVERIFY, OP_DROP)
	}
	script = append(script, OP_DROP, OP_DROP, OP_TRUE)
	leaf := NewBaseTapLeaf(script)
	tr := newP2MRTestTree(t, leaf)

	const amt = 50000
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(&wire.TxOut{Value: amt - 1000, PkScript: tr.pkScript})
	prevOuts := NewCannedPrevOutputFetcher(tr.pkScript, amt)
	sig, err := RawTxInTapscriptSignature(
		tx, NewTxSigHashes(tx, prevOuts), 0, amt, tr.pkScript, leaf,
		SigHashDefault, privKey,
	)
	require.NoError(t, err)

	tx.TxIn[0].Witness = tr.witness(sig)
	witnessSize := tx.TxIn[0].Witness.SerializeSize()
	require.Less(t, sigOpsDelta+witnessSize, checks*sigOpsDelta)

	err = runP2MRVectorInput(tx, 0, prevOuts, p2mrVectorConsensusFlags)
	require.True(t, IsErrorCode(err, ErrTaprootMaxSigOps), "%v", err)
}

// TestP2MRWitnessSigOps checks that P2MR spends add nothing to the legacy sig
// op count: like taproot, their tapscript leaves are limited by the
// per-input sig op budget instead.
func TestP2MRWitnessSigOps(t *testing.T) {
	t.Parallel()

	// A leaf full of OP_CHECKSIG would count 3 sig ops under witness v0.
	tr := newP2MRTestTree(t, NewBaseTapLeaf([]byte{
		OP_CHECKSIG, OP_CHECKSIG, OP_CHECKSIG,
	}))
	require.Equal(t, 0, GetWitnessSigOpCount(nil, tr.pkScript, tr.witness()))
}
