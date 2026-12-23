package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestUnprovenCheckpointDuplicateCoinbaseRecovers checks the reported IBD
// sequence in which a fork copies an unspent pre-BIP34 coinbase before an
// honest block later spends that output.
func TestUnprovenCheckpointDuplicateCoinbaseRecovers(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.BIP0034Height = 100_000
	honest := generateTestBlocks(t, &params, 130)

	// Spend block 5's coinbase at height 120, after coinbase maturity.
	oldCoinbase := honest[4].MsgBlock().Transactions[0]
	spend := wire.NewMsgTx(wire.TxVersion)
	spend.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash: oldCoinbase.TxHash(), Index: 0,
		},
		Sequence: wire.MaxTxInSequenceNum,
	})
	spend.AddTxOut(&wire.TxOut{
		Value:    oldCoinbase.TxOut[0].Value - 1000,
		PkScript: []byte{txscript.OP_TRUE},
	})
	for i := 119; i < len(honest); i++ {
		msg := honest[i].MsgBlock()
		if i == 119 {
			msg.Transactions = append(msg.Transactions, spend)
			msg.Header.MerkleRoot = blockchain.CalcMerkleRoot(
				[]*btcutil.Tx{
					btcutil.NewTx(msg.Transactions[0]),
					btcutil.NewTx(spend),
				}, false,
			)
		} else {
			msg.Header.PrevBlock = *honest[i-1].Hash()
		}
		require.True(t, solveTestBlock(&msg.Header, &params))
		honest[i] = btcutil.NewBlock(msg)
	}

	// The attacker extends checkpoint 20 with a copy of block 5's
	// coinbase. This fork ends before the next checkpoint at height 130.
	fork := make([]*btcutil.Block, 0, 5)
	prevHash := honest[19].Hash()
	prevTime := honest[19].MsgBlock().Header.Timestamp
	for height := int32(21); height <= 25; height++ {
		coinbase := createTestCoinbase(height, &params)
		if height == 21 {
			coinbase = oldCoinbase.Copy()
		}
		header := wire.BlockHeader{
			Version:    4,
			PrevBlock:  *prevHash,
			MerkleRoot: coinbase.TxHash(),
			Timestamp:  prevTime.Add(time.Minute),
			Bits:       params.PowLimitBits,
		}
		require.True(t, solveTestBlock(&header, &params))
		block := btcutil.NewBlock(&wire.MsgBlock{
			Header: header, Transactions: []*wire.MsgTx{coinbase},
		})
		fork = append(fork, block)
		prevHash = block.Hash()
		prevTime = header.Timestamp
	}
	params.Checkpoints = []chaincfg.Checkpoint{
		{Height: 20, Hash: honest[19].Hash()},
		{Height: 130, Hash: honest[129].Hash()},
	}

	sm, tearDown := makeMockSyncManager(t, &params)
	t.Cleanup(tearDown)
	attacker := startIBD(t, sm, 25)
	attackHeaders := wire.NewMsgHeaders()
	for _, block := range append(honest[:20:20], fork...) {
		require.NoError(t, attackHeaders.AddBlockHeader(
			&block.MsgBlock().Header,
		))
	}
	sm.handleHeadersMsg(&headersMsg{
		headers: attackHeaders, peer: attacker,
	})
	_, bestHeaderHeight := sm.chain.BestHeader()
	require.Equal(t, int32(25), bestHeaderHeight)
	for _, block := range fork {
		require.NotContains(t, sm.requestedBlocks, *block.Hash())
	}

	for _, block := range honest[:20] {
		require.Contains(t, sm.requestedBlocks, *block.Hash())
		sm.handleBlockMsg(&blockMsg{block: block, peer: attacker})
	}
	require.Equal(t, int32(20), sm.chain.BestSnapshot().Height)
	require.True(t, sm.ibdMode)
	for _, block := range fork {
		require.NotContains(t, sm.requestedBlocks, *block.Hash(),
			"checkpoint refill must not request the unproven fork")
	}
	_, orphan, err := sm.chain.ProcessBlock(
		fork[0], blockchain.BFFastAdd,
	)
	require.False(t, orphan)
	var ruleErr blockchain.RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, blockchain.ErrOverwriteTx, ruleErr.ErrorCode)
	require.Equal(t, int32(20), sm.chain.BestSnapshot().Height)

	replacement := newSyncCandidate(t, sm, 130)
	sm.handleDonePeerMsg(attacker)
	require.Same(t, replacement, sm.syncPeer)
	honestHeaders := wire.NewMsgHeaders()
	for _, block := range honest[20:] {
		require.NoError(t, honestHeaders.AddBlockHeader(
			&block.MsgBlock().Header,
		))
	}
	sm.handleHeadersMsg(&headersMsg{
		headers: honestHeaders, peer: replacement,
	})
	for _, block := range honest[20:] {
		require.Contains(t, sm.requestedBlocks, *block.Hash())
		sm.handleBlockMsg(&blockMsg{block: block, peer: replacement})
	}
	require.Equal(t, int32(130), sm.chain.BestSnapshot().Height)
	_, bestHeaderHeight = sm.chain.BestHeader()
	require.Equal(t, int32(130), bestHeaderHeight)
	require.False(t, sm.ibdMode)
}
