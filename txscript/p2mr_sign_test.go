// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// p2mrSignTest is a transaction with two P2MR inputs, spending outputs of a
// two-key tree.
type p2mrSignTest struct {
	keys      []*btcec.PrivateKey
	tree      *P2MRScriptTree
	tx        *wire.MsgTx
	amts      []int64
	prevOuts  *MultiPrevOutFetcher
	sigHashes *TxSigHashes
}

func newP2MRSignTest(t *testing.T) *p2mrSignTest {
	t.Helper()

	keys := make([]*btcec.PrivateKey, 2)
	leaves := make([]TapLeaf, 2)
	for i := range keys {
		var err error
		keys[i], err = btcec.NewPrivateKey()
		require.NoError(t, err)

		script, err := NewScriptBuilder().
			AddData(schnorr.SerializePubKey(keys[i].PubKey())).
			AddOp(OP_CHECKSIG).
			Script()
		require.NoError(t, err)
		leaves[i] = NewBaseTapLeaf(script)
	}
	tree := mustAssembleP2MRTree(t, leaves)

	tx := wire.NewMsgTx(2)
	amts := []int64{50_000, 70_000}
	prevOuts := NewMultiPrevOutFetcher(nil)
	for i, amt := range amts {
		op := wire.OutPoint{Hash: chainhash.Hash{byte(i + 1)}}
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: op})
		prevOuts.AddPrevOut(op, &wire.TxOut{
			Value: amt, PkScript: tree.PkScript(),
		})
	}
	tx.AddTxOut(&wire.TxOut{Value: 100_000, PkScript: tree.PkScript()})
	tx.AddTxOut(&wire.TxOut{Value: 10_000, PkScript: []byte{OP_RETURN}})

	return &p2mrSignTest{
		keys:      keys,
		tree:      tree,
		tx:        tx,
		amts:      amts,
		prevOuts:  prevOuts,
		sigHashes: NewTxSigHashes(tx, prevOuts),
	}
}

// verify runs the script engine on input idx under the standard flags.
func (s *p2mrSignTest) verify(idx int) error {
	vm, err := NewEngine(
		s.tree.PkScript(), s.tx, idx, StandardVerifyFlags, nil,
		s.sigHashes, s.amts[idx], s.prevOuts,
	)
	if err != nil {
		return err
	}

	return vm.Execute()
}

// TestP2MRWitnessSignature signs both inputs through each leaf with every
// hash type and checks that the engine accepts the result.
func TestP2MRWitnessSignature(t *testing.T) {
	t.Parallel()

	s := newP2MRSignTest(t)

	for _, hashType := range []SigHashType{
		SigHashDefault, SigHashAll, SigHashNone, SigHashSingle,
		SigHashAll | SigHashAnyOneCanPay,
		SigHashNone | SigHashAnyOneCanPay,
		SigHashSingle | SigHashAnyOneCanPay,
	} {
		for leafIdx, key := range s.keys {
			proof := &s.tree.LeafProofs[leafIdx]
			for idx := range s.tx.TxIn {
				witness, err := P2MRWitnessSignature(
					s.tx, s.sigHashes, idx, s.amts[idx],
					s.tree.PkScript(), proof, hashType, key,
				)
				require.NoError(t, err)
				require.Len(t, witness, 3)

				s.tx.TxIn[idx].Witness = witness
				require.NoError(t, s.verify(idx),
					"hash type %v, leaf %d, input %d",
					hashType, leafIdx, idx)
			}
		}
	}

	// A signature by the other leaf's key does not verify.
	witness, err := P2MRWitnessSignature(
		s.tx, s.sigHashes, 0, s.amts[0], s.tree.PkScript(),
		&s.tree.LeafProofs[0], SigHashDefault, s.keys[1],
	)
	require.NoError(t, err)
	s.tx.TxIn[0].Witness = witness
	require.Error(t, s.verify(0))
}

// TestP2MRSignatureChecks checks the leaf proofs the signing helpers refuse.
func TestP2MRSignatureChecks(t *testing.T) {
	t.Parallel()

	s := newP2MRSignTest(t)
	sign := func(pkScript []byte, proof *P2MRLeafProof) error {
		_, err := RawTxInP2MRSignature(
			s.tx, s.sigHashes, 0, s.amts[0], pkScript, proof,
			SigHashDefault, s.keys[0],
		)
		return err
	}

	proof := s.tree.LeafProofs[0]
	require.NoError(t, sign(s.tree.PkScript(), &proof))

	// Not a P2MR output script.
	p2tr := append([]byte{OP_1, OP_DATA_32}, s.tree.PkScript()[2:]...)
	err := sign(p2tr, &proof)
	require.True(t, IsErrorCode(err, ErrWitnessProgramMismatch), "%v", err)

	// No proof.
	err = sign(s.tree.PkScript(), nil)
	require.True(t, IsErrorCode(err, ErrP2MRInvalidScriptTree), "%v", err)

	// A proof for another tree.
	other := mustAssembleP2MRTree(t, p2mrTestLeaves(2))
	err = sign(s.tree.PkScript(), &other.LeafProofs[0])
	require.True(t, IsErrorCode(err, ErrWitnessProgramMismatch), "%v", err)

	// A proof with a broken Merkle path.
	broken := proof
	broken.ControlBlock.InclusionProof = append(
		[]byte(nil), proof.ControlBlock.InclusionProof...,
	)
	broken.ControlBlock.InclusionProof[0] ^= 0x01
	err = sign(s.tree.PkScript(), &broken)
	require.True(t, IsErrorCode(err, ErrWitnessProgramMismatch), "%v", err)

	// A leaf of an unknown version, which BIP 342 signatures do not
	// apply to.
	unknown, err := NewP2MRScriptTree(NewTapBranch(
		NewTapLeaf(0xc2, proof.Script), s.tree.LeafProofs[1].TapLeaf,
	))
	require.NoError(t, err)
	err = sign(unknown.PkScript(), &unknown.LeafProofs[0])
	require.True(t, IsErrorCode(err,
		ErrDiscourageUpgradeableTaprootVersion), "%v", err)

	// SIGHASH_SINGLE without a matching output.
	s.tx.TxOut = s.tx.TxOut[:1]
	_, err = RawTxInP2MRSignature(
		s.tx, NewTxSigHashes(s.tx, s.prevOuts), 1, s.amts[1],
		s.tree.PkScript(), &proof, SigHashSingle, s.keys[0],
	)
	require.Error(t, err)
}
