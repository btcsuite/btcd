// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mempool

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// p2mrTestScript returns the P2MR output script of BIP-360 vector
// p2mr_single_leaf_script_tree.
func p2mrTestScript(t *testing.T) []byte {
	t.Helper()

	merkleRoot, err := hex.DecodeString("c525714a7f49c28aedbbba78c005931a" +
		"81c234b2f6c99a73e4d06082adc8bf2b")
	require.NoError(t, err)

	script, err := txscript.PayToMerkleRootScript(merkleRoot)
	require.NoError(t, err)

	return script
}

// TestP2MROutputStandard checks that paying to a P2MR output is standard,
// with the same dust threshold as any other 34-byte witness output, while
// other witness version 2 programs stay non-standard.
func TestP2MROutputStandard(t *testing.T) {
	t.Parallel()

	p2mr := p2mrTestScript(t)
	require.NoError(t, checkPkScriptStandard(
		p2mr, txscript.GetScriptClass(p2mr),
	))

	// A witness version 2 program that is not 32 bytes is not P2MR.
	v2Short := append(
		[]byte{txscript.OP_2, txscript.OP_DATA_20},
		bytes.Repeat([]byte{0x01}, 20)...,
	)
	require.Error(t, checkPkScriptStandard(
		v2Short, txscript.GetScriptClass(v2Short),
	))

	// P2MR and P2TR outputs are the same size, so their dust thresholds
	// match.
	p2tr := append([]byte{txscript.OP_1}, p2mr[1:]...)
	require.Equal(t,
		GetDustThreshold(&wire.TxOut{PkScript: p2tr}),
		GetDustThreshold(&wire.TxOut{PkScript: p2mr}),
	)

	threshold := GetDustThreshold(&wire.TxOut{PkScript: p2mr})
	prevHash := chainhash.Hash{0x01}
	newTx := func(value int64, pkScript []byte) *btcutil.Tx {
		return btcutil.NewTx(&wire.MsgTx{
			Version: 1,
			TxIn: []*wire.TxIn{{
				PreviousOutPoint: wire.OutPoint{
					Hash: prevHash, Index: 1,
				},
				SignatureScript: bytes.Repeat([]byte{0x00}, 65),
				Sequence:        wire.MaxTxInSequenceNum,
			}},
			TxOut: []*wire.TxOut{{
				Value: value, PkScript: pkScript,
			}},
		})
	}
	check := func(tx *btcutil.Tx) error {
		return CheckTransactionStandard(
			tx, 300000, time.Now(), DefaultMinRelayTxFee, 1,
		)
	}

	require.NoError(t, check(newTx(threshold, p2mr)))
	require.Error(t, check(newTx(threshold-1, p2mr)))
	require.Error(t, check(newTx(threshold, v2Short)))
}

// TestP2MRInputStandard checks that the input standardness checks accept a
// P2MR input. Whether the spend is valid is left to script verification:
// until the P2MR rules are enforced, the standard verify flags reject it as
// an upgradeable witness program.
func TestP2MRInputStandard(t *testing.T) {
	t.Parallel()

	prevOut := wire.OutPoint{Hash: chainhash.Hash{0x02}, Index: 0}

	mockEntry := new(mockUtxoEntry)
	mockEntry.On("PkScript").Return(p2mrTestScript(t))

	mockView := new(mockUtxoView)
	mockView.On("LookupEntry", prevOut).Return(mockEntry)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: prevOut,
		Witness: wire.TxWitness{
			// Leaf script, control block.
			{txscript.OP_TRUE}, {0xc1},
		},
	})
	tx.AddTxOut(&wire.TxOut{Value: 1000, PkScript: p2mrTestScript(t)})

	require.NoError(t, checkInputsStandardWithView(
		btcutil.NewTx(tx), mockView,
	))
	mockView.AssertExpectations(t)
	mockEntry.AssertExpectations(t)
}

// TestP2MRStandardScriptFlags checks that the mempool applies the BIP-360
// P2MR spend rules only once the P2MR deployment is active, so that P2MR
// spends are not relayed before blocks validate them.
func TestP2MRStandardScriptFlags(t *testing.T) {
	t.Parallel()

	withoutP2MR := txscript.StandardVerifyFlags &^ txscript.ScriptVerifyP2MR

	// No deployment information: treat P2MR as not active.
	mp := New(&Config{})
	flags, err := mp.standardScriptFlags()
	require.NoError(t, err)
	require.Equal(t, withoutP2MR, flags)

	for _, active := range []bool{false, true} {
		var queried []uint32
		mp := New(&Config{
			IsDeploymentActive: func(id uint32) (bool, error) {
				queried = append(queried, id)
				return active, nil
			},
		})

		flags, err := mp.standardScriptFlags()
		require.NoError(t, err)
		require.Equal(t, []uint32{chaincfg.DeploymentP2MR}, queried)
		if active {
			require.Equal(t, txscript.StandardVerifyFlags, flags)
		} else {
			require.Equal(t, withoutP2MR, flags)
		}
	}

	// An error from the chain is returned.
	mp = New(&Config{
		IsDeploymentActive: func(uint32) (bool, error) {
			return false, errors.New("chain unavailable")
		},
	})
	_, err = mp.standardScriptFlags()
	require.Error(t, err)
}
