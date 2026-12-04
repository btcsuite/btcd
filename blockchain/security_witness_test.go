// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestPreSegwitBlockRejectsUnexpectedWitness checks that a peer cannot add
// witness bytes to a block from before the segwit deployment was active.
func TestPreSegwitBlockRejectsUnexpectedWitness(t *testing.T) {
	params := chaincfg.MainNetParams
	chain := newFakeChain(&params)
	prevNode := chain.bestChain.Tip()

	coinbase := wire.NewMsgTx(wire.TxVersion)
	coinbase.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash: chainhash.Hash{}, Index: wire.MaxPrevOutIndex,
		},
		SignatureScript: []byte{0x01, 0x01},
		Witness:         wire.TxWitness{{0x01}},
	})
	coinbase.AddTxOut(&wire.TxOut{Value: 0, PkScript: []byte{0x51}})
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header: wire.BlockHeader{
			Version:    1,
			PrevBlock:  prevNode.hash,
			MerkleRoot: coinbase.TxHash(),
			Timestamp:  time.Unix(prevNode.timestamp, 0).Add(10 * time.Minute),
			Bits:       params.PowLimitBits,
		},
		Transactions: []*wire.MsgTx{coinbase},
	})

	err := chain.checkBlockContext(block, prevNode, BFNone)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrUnexpectedWitness, ruleErr.ErrorCode)
}

// TestPreSegwitProcessBlockRejectsWitness checks the full block path and
// confirms that rejecting witness data does not poison the header hash.
func TestPreSegwitProcessBlockRejectsWitness(t *testing.T) {
	params := chaincfg.RegressionNetParams
	segwit := params.Deployments[chaincfg.DeploymentSegwit]
	segwit.AlwaysActiveHeight = 0
	segwit.DeploymentStarter = chaincfg.NewMedianTimeDeploymentStarter(
		time.Unix(4102444800, 0),
	)
	params.Deployments[chaincfg.DeploymentSegwit] = segwit
	chain, tearDown, err := chainSetup(t.Name(), &params)
	require.NoError(t, err)
	t.Cleanup(tearDown)
	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	segwitState, err := chain.deploymentState(
		chain.bestChain.Tip(), chaincfg.DeploymentSegwit,
	)
	require.NoError(t, err)
	require.Equal(t, ThresholdDefined, segwitState)
	clean, _, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)

	witnessedMsg := clean.MsgBlock().Copy()
	witnessedMsg.Transactions[0].TxIn[0].Witness = wire.TxWitness{{0x01}}
	witnessed := btcutil.NewBlock(witnessedMsg)
	require.Equal(t, *clean.Hash(), *witnessed.Hash())

	_, orphan, err := chain.ProcessBlock(witnessed, BFNone)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrUnexpectedWitness, ruleErr.ErrorCode)
	require.False(t, orphan)

	mainChain, orphan, err := chain.ProcessBlock(clean, BFNone)
	require.NoError(t, err)
	require.True(t, mainChain)
	require.False(t, orphan)
}

// TestFastAddChecksBlockWeight checks the weight bound even when the header
// chain reaches a checkpoint and other transaction checks are skipped.
func TestFastAddChecksBlockWeight(t *testing.T) {
	params := chaincfg.RegressionNetParams
	chain := newFakeChain(&params)
	prevNode := chain.bestChain.Tip()

	coinbase := wire.NewMsgTx(wire.TxVersion)
	nonce := make([]byte, CoinbaseWitnessDataLen)
	coinbase.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash: chainhash.Hash{}, Index: wire.MaxPrevOutIndex,
		},
		SignatureScript: []byte{txscript.OP_1, txscript.OP_0},
		Witness:         wire.TxWitness{nonce},
	})
	coinbase.AddTxOut(&wire.TxOut{Value: 0,
		PkScript: []byte{txscript.OP_TRUE}})

	spend := wire.NewMsgTx(wire.TxVersion)
	spend.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash: chainhash.Hash{0x01}, Index: 0,
		},
		Witness: wire.TxWitness{make([]byte, MaxBlockWeight-500)},
	})
	spend.AddTxOut(&wire.TxOut{Value: 0,
		PkScript: []byte{txscript.OP_TRUE}})

	witnessRoot := CalcMerkleRoot([]*btcutil.Tx{
		btcutil.NewTx(coinbase), btcutil.NewTx(spend),
	}, true)
	var preimage [2 * chainhash.HashSize]byte
	copy(preimage[:chainhash.HashSize], witnessRoot[:])
	copy(preimage[chainhash.HashSize:], nonce)
	commitment := chainhash.DoubleHashB(preimage[:])
	commitmentScript := append([]byte{
		txscript.OP_RETURN, 0x24, 0xaa, 0x21, 0xa9, 0xed,
	}, commitment...)
	coinbase.AddTxOut(&wire.TxOut{Value: 0, PkScript: commitmentScript})

	msg := &wire.MsgBlock{
		Header: wire.BlockHeader{
			Version:   4,
			PrevBlock: prevNode.hash,
			MerkleRoot: CalcMerkleRoot([]*btcutil.Tx{
				btcutil.NewTx(coinbase), btcutil.NewTx(spend),
			}, false),
			Timestamp: time.Unix(prevNode.timestamp, 0).Add(time.Minute),
			Bits:      params.PowLimitBits,
		},
		Transactions: []*wire.MsgTx{coinbase, spend},
	}
	block := btcutil.NewBlock(msg)
	require.LessOrEqual(t, msg.SerializeSize(), wire.MaxBlockPayload)
	require.LessOrEqual(t, msg.SerializeSizeStripped(), MaxBlockBaseSize)
	require.Greater(t, GetBlockWeight(block), int64(MaxBlockWeight))
	require.NoError(t, ValidateWitnessCommitment(block))

	err := chain.checkBlockContext(block, prevNode, BFFastAdd)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrBlockWeightTooHigh, ruleErr.ErrorCode)
}

// TestSignetDeploymentsActiveFromHeightOne checks the deployment states used
// by block connection for the first signet block.
func TestSignetDeploymentsActiveFromHeightOne(t *testing.T) {
	params := chaincfg.SigNetParams
	chain := newFakeChain(&params)
	for _, deployment := range []uint32{
		chaincfg.DeploymentCSV,
		chaincfg.DeploymentSegwit,
		chaincfg.DeploymentTaproot,
	} {
		state, err := chain.deploymentState(
			chain.bestChain.Tip(), deployment,
		)
		require.NoError(t, err)
		require.Equal(t, ThresholdActive, state)
	}
}
