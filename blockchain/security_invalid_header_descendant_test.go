// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestInvalidHeaderDescendantRejected checks that a failed block invalidates
// preannounced descendants before another header can extend their branch.
func TestInvalidHeaderDescendantRejected(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)
	coinbase := wire.NewMsgTx(wire.TxVersion)
	coinbase.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex},
		SignatureScript:  []byte{txscript.OP_1, txscript.OP_1},
	})
	coinbase.AddTxOut(&wire.TxOut{
		Value: 60e8, PkScript: []byte{txscript.OP_TRUE},
	})
	headerA := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  params.GenesisBlock.Header.Timestamp.Add(10 * time.Minute),
		Bits:       params.PowLimitBits,
	}
	require.True(t, testhelper.SolveBlock(&headerA))
	blockA := btcutil.NewBlock(&wire.MsgBlock{
		Header: headerA, Transactions: []*wire.MsgTx{coinbase},
	})
	_, err := chain.ProcessBlockHeader(&headerA, BFNone, false)
	require.NoError(t, err)

	headerB := wire.BlockHeader{
		Version: 4, PrevBlock: *blockA.Hash(),
		MerkleRoot: chainhash.Hash{0x02},
		Timestamp:  headerA.Timestamp.Add(time.Minute), Bits: params.PowLimitBits,
	}
	require.True(t, testhelper.SolveBlock(&headerB))
	_, err = chain.ProcessBlockHeader(&headerB, BFNone, false)
	require.NoError(t, err)
	bestHash, bestHeight := chain.BestHeader()
	require.Equal(t, headerB.BlockHash(), bestHash)
	require.Equal(t, int32(2), bestHeight)

	_, _, err = chain.ProcessBlock(blockA, BFNone)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrBadCoinbaseValue, ruleErr.ErrorCode)

	headerC := wire.BlockHeader{
		Version: 4, PrevBlock: headerB.BlockHash(),
		MerkleRoot: chainhash.Hash{0x03},
		Timestamp:  headerB.Timestamp.Add(time.Minute), Bits: params.PowLimitBits,
	}
	require.True(t, testhelper.SolveBlock(&headerC))
	_, err = chain.ProcessBlockHeader(&headerC, BFNone, false)
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrInvalidAncestorBlock, ruleErr.ErrorCode)
	bestHash, bestHeight = chain.BestHeader()
	require.Equal(t, *params.GenesisHash, bestHash)
	require.Zero(t, bestHeight)
}
