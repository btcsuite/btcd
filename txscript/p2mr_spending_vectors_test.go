// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// p2mrSpendingVectors is the layout of p2mr_spending.json.
type p2mrSpendingVectors struct {
	Version            int                      `json:"version"`
	ScriptPathSpending []p2mrSpendingTxVector   `json:"scriptPathSpending"`
	InvalidSpending    []p2mrInvalidSpendVector `json:"invalidSpending"`
}

type p2mrVectorUtxo struct {
	ScriptPubKey string `json:"scriptPubKey"`
	AmountSats   int64  `json:"amountSats"`
}

// p2mrSpendingTxVector is one transaction whose inputs all spend P2MR
// outputs.
type p2mrSpendingTxVector struct {
	Given struct {
		RawUnsignedTx string           `json:"rawUnsignedTx"`
		UtxosSpent    []p2mrVectorUtxo `json:"utxosSpent"`
	} `json:"given"`
	Intermediary struct {
		HashAmounts       string `json:"hashAmounts"`
		HashOutputs       string `json:"hashOutputs"`
		HashPrevouts      string `json:"hashPrevouts"`
		HashScriptPubkeys string `json:"hashScriptPubkeys"`
		HashSequences     string `json:"hashSequences"`
	} `json:"intermediary"`
	InputSpending []struct {
		Given struct {
			TxinIndex  int             `json:"txinIndex"`
			ScriptTree json.RawMessage `json:"scriptTree"`
			LeafID     int             `json:"leafId"`
			HashType   *int            `json:"hashType"`
			Annex      *string         `json:"annex"`
		} `json:"given"`
		Intermediary struct {
			LeafHash     string  `json:"leafHash"`
			MerkleRoot   string  `json:"merkleRoot"`
			ControlBlock string  `json:"controlBlock"`
			SigHash      *string `json:"sigHash"`
		} `json:"intermediary"`
		Expected struct {
			Witness []string `json:"witness"`
		} `json:"expected"`
		Comment string `json:"comment"`
	} `json:"inputSpending"`
	Auxiliary struct {
		FullySignedTx string `json:"fullySignedTx"`
	} `json:"auxiliary"`
}

// p2mrInvalidSpendVector is a one-input transaction whose spend of a P2MR
// output must fail.
type p2mrInvalidSpendVector struct {
	ID    string `json:"id"`
	Given struct {
		RawTx     string         `json:"rawTx"`
		UtxoSpent p2mrVectorUtxo `json:"utxoSpent"`
	} `json:"given"`
	Expected struct {
		Error string `json:"error"`
	} `json:"expected"`
	Comment string `json:"comment"`
}

// p2mrVectorConsensusFlags are the consensus flags of a block once the P2MR
// deployment is active.
const p2mrVectorConsensusFlags = p2mrTestConsensusFlags | ScriptVerifyP2MR

// p2mrInvalidSpendErrors maps the error each invalid spending vector expects
// to the btcd error code that implements it.
//
// A failed tapscript signature check is reported as ErrNullFail, since BIP 342
// requires a non-empty signature to be valid. That includes the undefined
// hash type 0x80: calcTaprootSignatureHashRaw rejects it, but the tapscript
// signature verifier reports any sighash error as an invalid signature (see
// the TODO in baseTapscriptSigVerifier.Verify). The spend is rejected either
// way, as the vector's comment allows.
var p2mrInvalidSpendErrors = map[string]ErrorCode{
	"p2mr_spend_invalid_signature":            ErrNullFail,
	"p2mr_spend_tampered_merkle_path":         ErrWitnessProgramMismatch,
	"p2mr_spend_control_byte_low_bit_zero":    ErrP2MRControlBlockParity,
	"p2mr_spend_single_witness_element":       ErrP2MRWitnessTooSmall,
	"p2mr_spend_two_elements_ending_in_annex": ErrP2MRWitnessTooSmall,
	"p2mr_spend_control_block_too_deep":       ErrControlBlockTooLarge,
	"p2mr_spend_empty_witness":                ErrWitnessProgramEmpty,
	"p2mr_spend_empty_control_block":          ErrControlBlockTooSmall,
	"p2mr_spend_control_block_bad_length":     ErrControlBlockInvalidLength,
	"p2mr_spend_undefined_hash_type":          ErrNullFail,
	"p2mr_spend_depth_zero_missing_signature": ErrInvalidStackOperation,
}

func loadP2MRSpendingVectors(t *testing.T) p2mrSpendingVectors {
	t.Helper()

	var vectors p2mrSpendingVectors
	require.NoError(t, json.Unmarshal(
		readBIP360Vectors(t, "p2mr_spending.json"), &vectors,
	))
	require.Equal(t, 1, vectors.Version)
	require.NotEmpty(t, vectors.ScriptPathSpending)
	require.NotEmpty(t, vectors.InvalidSpending)

	return vectors
}

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	require.NoError(t, err)

	return b
}

func mustDecodeTx(t *testing.T, s string) *wire.MsgTx {
	t.Helper()

	tx := wire.NewMsgTx(0)
	require.NoError(t, tx.Deserialize(bytes.NewReader(mustDecodeHex(t, s))))

	return tx
}

// runP2MRVectorInput validates input idx of tx with the given flags.
func runP2MRVectorInput(tx *wire.MsgTx, idx int, prevOuts PrevOutputFetcher,
	flags ScriptFlags) error {

	prevOut := prevOuts.FetchPrevOutput(tx.TxIn[idx].PreviousOutPoint)
	vm, err := NewEngine(
		prevOut.PkScript, tx, idx, flags, nil,
		NewTxSigHashes(tx, prevOuts), prevOut.Value, prevOuts,
	)
	if err != nil {
		return err
	}

	return vm.Execute()
}

// TestBIP360SpendingVectors checks every valid spend in p2mr_spending.json:
// the BIP 341 midstate hashes, each input's leaf hash, Merkle root, control
// block and signature hash, the witness of the fully signed transaction, and
// that btcd's script engine accepts every input once P2MR is enforced.
func TestBIP360SpendingVectors(t *testing.T) {
	t.Parallel()

	vectors := loadP2MRSpendingVectors(t)
	for g, group := range vectors.ScriptPathSpending {
		tx := mustDecodeTx(t, group.Given.RawUnsignedTx)
		signedTx := mustDecodeTx(t, group.Auxiliary.FullySignedTx)
		require.Equal(t, tx.TxHash(), signedTx.TxHash(), "group %d", g)
		require.Len(t, group.Given.UtxosSpent, len(tx.TxIn))

		prevOuts := NewMultiPrevOutFetcher(nil)
		for i, utxo := range group.Given.UtxosSpent {
			prevOuts.AddPrevOut(tx.TxIn[i].PreviousOutPoint, &wire.TxOut{
				Value:    utxo.AmountSats,
				PkScript: mustDecodeHex(t, utxo.ScriptPubKey),
			})
		}

		// The BIP 341 midstate. Every input spends a P2MR output, so
		// this also checks that NewTxSigHashes computes it for them.
		sigHashes := NewTxSigHashes(tx, prevOuts)
		mid := group.Intermediary
		require.Equal(t, mid.HashPrevouts,
			hex.EncodeToString(sigHashes.HashPrevOutsV1[:]))
		require.Equal(t, mid.HashSequences,
			hex.EncodeToString(sigHashes.HashSequenceV1[:]))
		require.Equal(t, mid.HashOutputs,
			hex.EncodeToString(sigHashes.HashOutputsV1[:]))
		require.Equal(t, mid.HashAmounts,
			hex.EncodeToString(sigHashes.HashInputAmountsV1[:]))
		require.Equal(t, mid.HashScriptPubkeys,
			hex.EncodeToString(sigHashes.HashInputScriptsV1[:]))

		for _, in := range group.InputSpending {
			idx := in.Given.TxinIndex
			name := in.Comment

			_, leaves, err := decodeP2MRVectorTree(in.Given.ScriptTree)
			require.NoError(t, err, name)
			require.Less(t, in.Given.LeafID, len(leaves), name)
			leaf := leaves[in.Given.LeafID]

			leafHash := leaf.leaf.TapHash()
			require.Equal(t, in.Intermediary.LeafHash,
				hex.EncodeToString(leafHash[:]), name)
			require.Equal(t, in.Intermediary.ControlBlock,
				hex.EncodeToString(p2mrTestControlBlock(leaf)), name)

			// The control block proves the leaf against the
			// spent output's witness program.
			cb, err := ParseP2MRControlBlock(
				mustDecodeHex(t, in.Intermediary.ControlBlock),
			)
			require.NoError(t, err, name)
			prevOut := prevOuts.FetchPrevOutput(
				tx.TxIn[idx].PreviousOutPoint,
			)
			require.Equal(t, in.Intermediary.MerkleRoot,
				hex.EncodeToString(prevOut.PkScript[2:]), name)
			require.NoError(t, VerifyP2MRLeafCommitment(
				cb, prevOut.PkScript[2:], leaf.leaf.Script,
			), name)

			// The signature hash is the BIP 342 one.
			if in.Given.HashType != nil {
				require.NotNil(t, in.Intermediary.SigHash, name)

				var opts []TaprootSigHashOption
				if in.Given.Annex != nil {
					opts = append(opts, WithAnnex(
						mustDecodeHex(t, *in.Given.Annex),
					))
				}
				sigHash, err := CalcTapscriptSignaturehash(
					sigHashes, SigHashType(*in.Given.HashType),
					tx, idx, prevOuts, leaf.leaf, opts...,
				)
				require.NoError(t, err, name)
				require.Equal(t, *in.Intermediary.SigHash,
					hex.EncodeToString(sigHash), name)
			}

			// The fully signed transaction carries the expected
			// witness.
			witness := make([]string, len(signedTx.TxIn[idx].Witness))
			for i, w := range signedTx.TxIn[idx].Witness {
				witness[i] = hex.EncodeToString(w)
			}
			require.Equal(t, in.Expected.Witness, witness, name)

			// And the engine accepts the spend.
			require.NoError(t, runP2MRVectorInput(
				signedTx, idx, prevOuts, p2mrVectorConsensusFlags,
			), name)
		}

		// Every input of the transaction is covered by a vector.
		require.Len(t, group.InputSpending, len(tx.TxIn), "group %d", g)
	}
}

// TestBIP360InvalidSpendingVectors checks that btcd's script engine rejects
// every invalid spend in p2mr_spending.json once P2MR is enforced, with the
// error the vector expects, and accepts every one of them while it is not:
// the P2MR rules only restrict what was valid before, as a soft fork must.
func TestBIP360InvalidSpendingVectors(t *testing.T) {
	t.Parallel()

	vectors := loadP2MRSpendingVectors(t)
	require.Len(t, vectors.InvalidSpending, len(p2mrInvalidSpendErrors))

	for _, v := range vectors.InvalidSpending {
		t.Run(v.ID, func(t *testing.T) {
			t.Parallel()

			wantCode, ok := p2mrInvalidSpendErrors[v.ID]
			require.True(t, ok, "no error mapping for %s (%q)",
				v.ID, v.Expected.Error)

			tx := mustDecodeTx(t, v.Given.RawTx)
			require.Len(t, tx.TxIn, 1)
			prevOuts := NewCannedPrevOutputFetcher(
				mustDecodeHex(t, v.Given.UtxoSpent.ScriptPubKey),
				v.Given.UtxoSpent.AmountSats,
			)

			err := runP2MRVectorInput(
				tx, 0, prevOuts, p2mrVectorConsensusFlags,
			)
			require.True(t, IsErrorCode(err, wantCode),
				"want %v (%q), got %v", wantCode,
				v.Expected.Error, err)

			err = runP2MRVectorInput(
				tx, 0, prevOuts,
				p2mrVectorConsensusFlags&^ScriptVerifyP2MR,
			)
			require.NoError(t, err)
		})
	}
}
