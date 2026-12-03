package psbt

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestGetTxFeeRejectsInvalidAmounts prevents malformed UTXO and output values
// from producing a fee that a signer could compare with its spending limit.
func TestGetTxFeeRejectsInvalidAmounts(t *testing.T) {
	for _, test := range []struct {
		name       string
		inputs     []int64
		outputs    []int64
		nonWitness bool
	}{
		{name: "negative witness input", inputs: []int64{-1}, outputs: []int64{0}},
		{name: "over-limit witness input", inputs: []int64{btcutil.MaxSatoshi + 1}, outputs: []int64{0}},
		{name: "aggregate input overflow", inputs: []int64{btcutil.MaxSatoshi, 1}, outputs: []int64{0}},
		{name: "negative non-witness input", inputs: []int64{-1}, outputs: []int64{0}, nonWitness: true},
		{name: "negative output", inputs: []int64{100_000}, outputs: []int64{-1}},
		{name: "aggregate output overflow", inputs: []int64{100_000}, outputs: []int64{btcutil.MaxSatoshi, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			unsignedTx := wire.NewMsgTx(2)
			for range test.inputs {
				unsignedTx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
			}
			for _, value := range test.outputs {
				unsignedTx.AddTxOut(wire.NewTxOut(value, []byte{0x51}))
			}
			packet, err := NewFromUnsignedTx(unsignedTx)
			require.NoError(t, err)
			for i, value := range test.inputs {
				if test.nonWitness {
					packet.Inputs[i].NonWitnessUtxo = &wire.MsgTx{
						TxOut: []*wire.TxOut{wire.NewTxOut(value, []byte{0x51})},
					}
				} else {
					packet.Inputs[i].WitnessUtxo = wire.NewTxOut(value, []byte{0x51})
				}
			}

			fee, err := packet.GetTxFee()
			require.Error(t, err)
			require.Zero(t, fee)
		})
	}
}

// TestGetTxFeeAcceptsMaximumAmount keeps the valid money-range boundary
// separate from the aggregate-overflow cases.
func TestGetTxFeeAcceptsMaximumAmount(t *testing.T) {
	unsignedTx := wire.NewMsgTx(2)
	unsignedTx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	unsignedTx.AddTxOut(wire.NewTxOut(btcutil.MaxSatoshi, []byte{0x51}))
	packet, err := NewFromUnsignedTx(unsignedTx)
	require.NoError(t, err)
	packet.Inputs[0].WitnessUtxo = wire.NewTxOut(
		btcutil.MaxSatoshi, []byte{0x51},
	)

	fee, err := packet.GetTxFee()
	require.NoError(t, err)
	require.Zero(t, fee)
}
