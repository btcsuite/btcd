package psbt

import (
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestSignRejectsConflictingUtxos requires the witness output used for signing
// to match the output of the txid-verified previous transaction.
func TestSignRejectsConflictingUtxos(t *testing.T) {
	pub, err := hex.DecodeString("03089dc10c7ac6db54f91329af617333db388cead0c231f723379d1b99030b02dc")
	require.NoError(t, err)
	sig, err := hex.DecodeString("3044022062eb7a556107a7c73f45ac4ab5a1dddf6f7075fb1275969a7f383efff784bcb202200c05dbb7470dbf2f08557dd356c7325c1ed30913e996cd3840945db12228da5f01")
	require.NoError(t, err)
	pkScript := append([]byte{0x00, 0x14}, address.Hash160(pub)...)

	for _, test := range []struct {
		name           string
		witnessValue   int64
		witnessScript  []byte
		outputIndex    uint32
		omitWitness    bool
		omitNonWitness bool
		wantError      bool
	}{
		{name: "matching", witnessValue: 100_000, witnessScript: pkScript},
		{name: "amount mismatch", witnessValue: 1, witnessScript: pkScript, wantError: true},
		{name: "script mismatch", witnessValue: 100_000, witnessScript: append([]byte(nil), pkScript[:len(pkScript)-1]...), wantError: true},
		{name: "missing previous output", witnessValue: 100_000, witnessScript: pkScript, outputIndex: 1, wantError: true},
		{name: "missing previous output without witness", outputIndex: 1, omitWitness: true, wantError: true},
		{name: "missing both UTXOs", omitWitness: true, omitNonWitness: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			previous := wire.NewMsgTx(2)
			previous.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
			previous.AddTxOut(wire.NewTxOut(100_000, pkScript))
			previousHash := previous.TxHash()
			spending := wire.NewMsgTx(2)
			spending.AddTxIn(wire.NewTxIn(
				wire.NewOutPoint(&previousHash, test.outputIndex), nil, nil,
			))
			spending.AddTxOut(wire.NewTxOut(90_000, []byte{0x51}))
			packet, err := NewFromUnsignedTx(spending)
			require.NoError(t, err)
			if !test.omitNonWitness {
				packet.Inputs[0].NonWitnessUtxo = previous
			}
			if !test.omitWitness {
				packet.Inputs[0].WitnessUtxo = wire.NewTxOut(
					test.witnessValue, test.witnessScript,
				)
			}
			updater, err := NewUpdater(packet)
			require.NoError(t, err)

			outcome, err := updater.Sign(0, sig, pub, nil, nil)
			if test.wantError {
				require.ErrorIs(t, err, ErrInvalidSignatureForInput)
				require.Equal(t, SignOutcome(SignInvalid), outcome)
				require.Empty(t, packet.Inputs[0].PartialSigs)
				return
			}
			require.NoError(t, err)
			require.Equal(t, SignOutcome(SignSuccesful), outcome)
			require.Len(t, packet.Inputs[0].PartialSigs, 1)
		})
	}
}

// TestFinalizeRejectsInconsistentUtxos checks the finalizer path for PSBTs
// that were signed without passing through Updater.Sign.
func TestFinalizeRejectsInconsistentUtxos(t *testing.T) {
	pub, err := hex.DecodeString("03089dc10c7ac6db54f91329af617333db388cead0c231f723379d1b99030b02dc")
	require.NoError(t, err)
	sig, err := hex.DecodeString("3044022062eb7a556107a7c73f45ac4ab5a1dddf6f7075fb1275969a7f383efff784bcb202200c05dbb7470dbf2f08557dd356c7325c1ed30913e996cd3840945db12228da5f01")
	require.NoError(t, err)
	witnessScript := append([]byte{0x00, 0x14}, address.Hash160(pub)...)

	for _, test := range []struct {
		name         string
		outputIndex  uint32
		withWitness  bool
		witnessValue int64
	}{
		{name: "missing previous output", outputIndex: 1},
		{name: "conflicting descriptions", withWitness: true, witnessValue: 1},
		{name: "matching descriptions", withWitness: true, witnessValue: 100_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			previous := wire.NewMsgTx(2)
			previous.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
			previous.AddTxOut(wire.NewTxOut(100_000, witnessScript))
			previousHash := previous.TxHash()
			spending := wire.NewMsgTx(2)
			spending.AddTxIn(wire.NewTxIn(
				wire.NewOutPoint(&previousHash, test.outputIndex), nil, nil,
			))
			spending.AddTxOut(wire.NewTxOut(90_000, []byte{0x51}))
			packet, err := NewFromUnsignedTx(spending)
			require.NoError(t, err)
			packet.Inputs[0].NonWitnessUtxo = previous
			packet.Inputs[0].PartialSigs = []*PartialSig{{
				PubKey: pub, Signature: sig,
			}}
			if test.withWitness {
				packet.Inputs[0].WitnessUtxo = wire.NewTxOut(
					test.witnessValue, witnessScript,
				)
			}
			require.NoError(t, packet.SanityCheck())

			if test.name == "matching descriptions" {
				finalized, err := MaybeFinalize(packet, 0)
				require.NoError(t, err)
				require.True(t, finalized)
				return
			}
			finalized, err := MaybeFinalize(packet, 0)
			require.ErrorIs(t, err, ErrNotFinalizable)
			require.False(t, finalized)
			require.Empty(t, packet.Inputs[0].FinalScriptSig)
			require.Empty(t, packet.Inputs[0].FinalScriptWitness)
			require.ErrorIs(t, Finalize(packet, 0), ErrInvalidPsbtFormat)

			// Finalization does not excuse inconsistent metadata.
			packet.Inputs[0].FinalScriptWitness = []byte{0}
			require.ErrorIs(t, MaybeFinalizeAll(packet), ErrNotFinalizable)
		})
	}
}
