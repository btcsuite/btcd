package psbt

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// TestFinalizeTaprootKeySpendSigHash checks that a key spend signature has to
// match the sighash type of its input.
func TestFinalizeTaprootKeySpendSigHash(t *testing.T) {
	sig := bytes.Repeat([]byte{0x01}, schnorrSigMinLength)
	sigWithFlag := func(flag txscript.SigHashType) []byte {
		return append(bytes.Clone(sig), byte(flag))
	}

	testCases := []struct {
		name    string
		sigHash txscript.SigHashType
		sig     []byte
		witness []byte
	}{{
		name:    "same flag",
		sigHash: txscript.SigHashSingle,
		sig:     sigWithFlag(txscript.SigHashSingle),
		witness: sigWithFlag(txscript.SigHashSingle),
	}, {
		name:    "different flag",
		sigHash: txscript.SigHashAll,
		sig:     sigWithFlag(txscript.SigHashNone),
	}, {
		name:    "missing flag is appended",
		sigHash: txscript.SigHashAll,
		sig:     sig,
		witness: sigWithFlag(txscript.SigHashAll),
	}, {
		name:    "no sighash type",
		sig:     sigWithFlag(txscript.SigHashAll),
		witness: sigWithFlag(txscript.SigHashAll),
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			packet := taprootMultiATestPacket(t, nil, nil)
			input := &packet.Inputs[0]
			input.TaprootLeafScript = nil
			input.SighashType = tc.sigHash
			input.TaprootKeySpendSig = tc.sig

			err := Finalize(packet, 0)
			if tc.witness == nil {
				require.ErrorIs(t, err, ErrInvalidSigHashFlags)
				require.Nil(t, input.FinalScriptWitness)
				return
			}
			require.NoError(t, err)

			finalTx, err := Extract(packet)
			require.NoError(t, err)
			require.Equal(
				t, tc.witness, finalTx.TxIn[0].Witness[0],
			)
		})
	}
}

// TestFinalizeTaprootScriptSpendSigHash checks that every script spend
// signature has to match the sighash type of its input.
func TestFinalizeTaprootScriptSpendSigHash(t *testing.T) {
	keyA := bytes.Repeat([]byte{0x02}, 32)
	keyB := bytes.Repeat([]byte{0x03}, 32)
	script, err := txscript.NewScriptBuilder().
		AddData(keyA).AddOp(txscript.OP_CHECKSIG).
		AddData(keyB).AddOp(txscript.OP_CHECKSIGADD).
		AddInt64(2).AddOp(txscript.OP_NUMEQUAL).Script()
	require.NoError(t, err)

	testCases := []struct {
		name        string
		sigHash     txscript.SigHashType
		sigHashA    txscript.SigHashType
		sigHashB    txscript.SigHashType
		expectedErr error
	}{{
		name:     "same flags",
		sigHash:  txscript.SigHashAll,
		sigHashA: txscript.SigHashAll,
		sigHashB: txscript.SigHashAll,
	}, {
		name:        "second signature has a different flag",
		sigHash:     txscript.SigHashAll,
		sigHashA:    txscript.SigHashAll,
		sigHashB:    txscript.SigHashNone,
		expectedErr: ErrInvalidSigHashFlags,
	}, {
		name:        "signature without a flag",
		sigHash:     txscript.SigHashAll,
		sigHashA:    txscript.SigHashDefault,
		sigHashB:    txscript.SigHashAll,
		expectedErr: ErrInvalidSigHashFlags,
	}, {
		name:     "no sighash type",
		sigHashA: txscript.SigHashAll,
		sigHashB: txscript.SigHashNone,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sig := bytes.Repeat([]byte{0x01}, schnorrSigMinLength)
			packet := taprootMultiATestPacket(
				t, script, []*TaprootScriptSpendSig{{
					XOnlyPubKey: keyA,
					Signature:   sig,
					SigHash:     tc.sigHashA,
				}, {
					XOnlyPubKey: keyB,
					Signature:   sig,
					SigHash:     tc.sigHashB,
				}},
			)
			packet.Inputs[0].SighashType = tc.sigHash

			err := Finalize(packet, 0)
			require.ErrorIs(t, err, tc.expectedErr)
		})
	}
}
