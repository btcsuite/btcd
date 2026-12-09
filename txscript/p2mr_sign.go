// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// RawTxInP2MRSignature returns a BIP 342 Schnorr signature for input idx of
// tx, which spends the P2MR output pkScript of amt satoshis through the leaf
// of the given proof. The signature commits to the leaf, as BIP-360 requires,
// and has hashType appended unless it is SigHashDefault.
//
// The proof must be for a base (0xc0) tapscript leaf that pkScript commits
// to. sigHashes must have been computed with NewTxSigHashes from a prevout
// fetcher that knows every input's previous output, as the signature commits
// to all of them unless hashType has SigHashAnyOneCanPay. An annex is not
// supported.
func RawTxInP2MRSignature(tx *wire.MsgTx, sigHashes *TxSigHashes, idx int,
	amt int64, pkScript []byte, proof *P2MRLeafProof, hashType SigHashType,
	privKey *btcec.PrivateKey) ([]byte, error) {

	if err := checkP2MRLeafProof(pkScript, proof); err != nil {
		return nil, err
	}

	if proof.LeafVersion != BaseLeafVersion {
		str := fmt.Sprintf("cannot sign for P2MR leaf version %#02x, "+
			"only %#02x", byte(proof.LeafVersion),
			byte(BaseLeafVersion))
		return nil, scriptError(ErrDiscourageUpgradeableTaprootVersion,
			str)
	}

	return RawTxInTapscriptSignature(
		tx, sigHashes, idx, amt, pkScript, proof.TapLeaf, hashType,
		privKey,
	)
}

// P2MRWitnessSignature returns the complete witness that spends input idx of
// tx through a single-signature leaf, such as "<key> OP_CHECKSIG": the
// signature from RawTxInP2MRSignature, the leaf script and the control
// block. Its arguments and checks are those of RawTxInP2MRSignature.
func P2MRWitnessSignature(tx *wire.MsgTx, sigHashes *TxSigHashes, idx int,
	amt int64, pkScript []byte, proof *P2MRLeafProof, hashType SigHashType,
	privKey *btcec.PrivateKey) (wire.TxWitness, error) {

	sig, err := RawTxInP2MRSignature(
		tx, sigHashes, idx, amt, pkScript, proof, hashType, privKey,
	)
	if err != nil {
		return nil, err
	}

	return proof.Witness(sig), nil
}

// checkP2MRLeafProof checks that pkScript is a P2MR output script and that
// the proof's control block proves its leaf is committed to by it, so that a
// signature is never made for a leaf that cannot spend the output.
func checkP2MRLeafProof(pkScript []byte, proof *P2MRLeafProof) error {
	if !IsPayToMerkleRoot(pkScript) {
		return scriptError(ErrWitnessProgramMismatch,
			"previous output script is not a P2MR script")
	}
	if proof == nil {
		return scriptError(ErrP2MRInvalidScriptTree,
			"missing P2MR leaf proof")
	}

	cb := proof.ControlBlock
	cb.LeafVersion = proof.LeafVersion

	return VerifyP2MRLeafCommitment(&cb, pkScript[2:], proof.Script)
}
