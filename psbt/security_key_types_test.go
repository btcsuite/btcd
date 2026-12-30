package psbt

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
)

// TestRejectsWrappedUnsignedTxType rejects a CompactSize type that would
// truncate to the required unsigned transaction type.
func TestRejectsWrappedUnsignedTxType(t *testing.T) {
	unsignedTx, _ := strictnessTxPair(t)
	serializedTx := serializeTxForStrictness(t, unsignedTx, true)

	var raw bytes.Buffer
	_, err := raw.Write(psbtMagic[:])
	require.NoError(t, err)
	require.NoError(t, serializeKVpair(
		&raw, []byte{0xfd, 0x00, 0x01}, serializedTx,
	))
	require.NoError(t, raw.WriteByte(0x00))
	require.NoError(t, raw.WriteByte(0x00))
	require.NoError(t, raw.WriteByte(0x00))

	_, err = NewFromRawBytes(bytes.NewReader(raw.Bytes()), false)
	require.ErrorIs(t, err, ErrInvalidPsbtFormat)
}

// TestUnknownKeyTypesRoundTrip preserves CompactSize key types in every map.
func TestUnknownKeyTypesRoundTrip(t *testing.T) {
	for _, scope := range []string{"global", "input", "output"} {
		t.Run(scope, func(t *testing.T) {
			unsignedTx, _ := strictnessTxPair(t)
			packet, err := NewFromUnsignedTx(unsignedTx)
			require.NoError(t, err)

			unknowns := []*Unknown{
				{Key: []byte{0xfd, 0x00, 0x01}, Value: []byte{0x01}},
				{Key: []byte{0xfe, 0x00, 0x00, 0x01, 0x00}, Value: []byte{0x02}},
			}
			switch scope {
			case "global":
				packet.Unknowns = unknowns
			case "input":
				packet.Inputs[0].Unknowns = unknowns
			case "output":
				packet.Outputs[0].Unknowns = unknowns
			}

			var raw bytes.Buffer
			require.NoError(t, packet.Serialize(&raw))
			parsed, err := NewFromRawBytes(bytes.NewReader(raw.Bytes()), false)
			require.NoError(t, err)

			var parsedUnknowns []*Unknown
			switch scope {
			case "global":
				parsedUnknowns = parsed.Unknowns
			case "input":
				parsedUnknowns = parsed.Inputs[0].Unknowns
			case "output":
				parsedUnknowns = parsed.Outputs[0].Unknowns
			}
			require.Equal(t, unknowns, parsedUnknowns)

			var roundTrip bytes.Buffer
			require.NoError(t, parsed.Serialize(&roundTrip))
			require.Equal(t, raw.Bytes(), roundTrip.Bytes())
		})
	}
}

// TestTaprootMerkleRootLength only accepts a 32-byte hash as the taproot merkle
// root of an input.
func TestTaprootMerkleRootLength(t *testing.T) {
	for _, size := range []int{0, 1, 31, 32, 33, 64} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			unsignedTx, _ := strictnessTxPair(t)
			packet, err := NewFromUnsignedTx(unsignedTx)
			require.NoError(t, err)

			root := bytes.Repeat([]byte{0x01}, size)
			packet.Inputs[0].TaprootMerkleRoot = root

			var raw bytes.Buffer
			require.NoError(t, packet.Serialize(&raw))

			parsed, err := NewFromRawBytes(
				bytes.NewReader(raw.Bytes()), false,
			)
			if size != chainhash.HashSize {
				require.ErrorIs(t, err, ErrInvalidKeyData)
				return
			}
			require.NoError(t, err)
			require.Equal(
				t, root, parsed.Inputs[0].TaprootMerkleRoot,
			)
		})
	}
}
