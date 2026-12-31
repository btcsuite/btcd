package psbt

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

func TestPInputSighashDefaultDuplicateAndRoundTrip(t *testing.T) {
	var zeroSighash [4]byte
	var allSighash [4]byte
	binary.LittleEndian.PutUint32(allSighash[:], uint32(txscript.SigHashAll))

	t.Run("duplicate after SIGHASH_DEFAULT is rejected", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, serializeKVPairWithType(&buf, uint8(SighashType), nil, zeroSighash[:]))
		require.NoError(t, serializeKVPairWithType(&buf, uint8(SighashType), nil, allSighash[:]))
		buf.WriteByte(0x00)

		var pi PInput
		err := pi.deserialize(&buf)
		require.ErrorIs(t, err, ErrDuplicateKey)
	})

	t.Run("explicit SIGHASH_DEFAULT round-trips on serialize", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, serializeKVPairWithType(&buf, uint8(SighashType), nil, zeroSighash[:]))
		buf.WriteByte(0x00)

		var pi PInput
		require.NoError(t, pi.deserialize(&buf))
		require.Equal(t, txscript.SigHashDefault, pi.SighashType)
		require.True(t, pi.hasSighashType)

		var out bytes.Buffer
		require.NoError(t, pi.serialize(&out))
		out.WriteByte(0x00)

		var roundTripped PInput
		require.NoError(t, roundTripped.deserialize(&out))
		require.Equal(t, txscript.SigHashDefault, roundTripped.SighashType)
		require.True(t, roundTripped.hasSighashType)
	})

	t.Run("unset sighash type is omitted on serialize", func(t *testing.T) {
		pi := NewPsbtInput(nil, nil)

		var out bytes.Buffer
		require.NoError(t, pi.serialize(&out))
		require.Empty(t, out.Bytes())
	})

	t.Run("updater AddInSighashType with SigHashDefault serializes", func(t *testing.T) {
		packet, err := New(nil, nil, 2, 0, nil)
		require.NoError(t, err)
		packet.Inputs = []PInput{{}}

		updater, err := NewUpdater(packet)
		require.NoError(t, err)
		require.NoError(t, updater.AddInSighashType(txscript.SigHashDefault, 0))
		require.True(t, packet.Inputs[0].hasSighashType)

		var out bytes.Buffer
		require.NoError(t, packet.Inputs[0].serialize(&out))
		out.WriteByte(0x00)

		var roundTripped PInput
		require.NoError(t, roundTripped.deserialize(&out))
		require.Equal(t, txscript.SigHashDefault, roundTripped.SighashType)
		require.True(t, roundTripped.hasSighashType)
	})
}

func TestPInputTaprootMerkleRootValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int
		wantErr error
	}{
		{name: "empty", size: 0, wantErr: ErrInvalidKeyData},
		{name: "too short", size: chainhash.HashSize - 1, wantErr: ErrInvalidKeyData},
		{name: "too long", size: chainhash.HashSize + 1, wantErr: ErrInvalidKeyData},
		{name: "valid 32 bytes", size: chainhash.HashSize, wantErr: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			val := bytes.Repeat([]byte{0xab}, tc.size)
			require.NoError(t, serializeKVPairWithType(&buf, uint8(TaprootMerkleRootType), nil, val))
			buf.WriteByte(0x00)

			var pi PInput
			err := pi.deserialize(&buf)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}

			require.NoError(t, err)
			require.Equal(t, val, pi.TaprootMerkleRoot)
		})
	}

	t.Run("non-nil empty merkle root is omitted on serialize", func(t *testing.T) {
		pi := PInput{TaprootMerkleRoot: []byte{}}

		var out bytes.Buffer
		require.NoError(t, pi.serialize(&out))
		require.Empty(t, out.Bytes())
	})
}
