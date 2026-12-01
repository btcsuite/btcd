package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestIBDIgnoresHeadersFromOtherPeers(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	syncPeer := startIBD(t, sm, 2)
	otherPeer := newSyncCandidate(t, sm, 2)
	header := generateTestBlocks(t, &params, 1)[0].MsgBlock().Header
	msg := wire.NewMsgHeaders()
	require.NoError(t, msg.AddBlockHeader(&header))
	sm.lastProgressTime = time.Time{}
	sm.handleHeadersMsg(&headersMsg{headers: msg, peer: otherPeer})

	_, bestHeight := sm.chain.BestHeader()
	require.Equal(t, int32(0), bestHeight)
	require.Equal(t, syncPeer, sm.syncPeer)
	require.True(t, sm.lastProgressTime.IsZero())
	require.Empty(t, sm.requestedBlocks)
}

func TestKnownHeadersDoNotResetIBDStallTimer(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	syncPeer := startIBD(t, sm, 2)
	header := generateTestBlocks(t, &params, 1)[0].MsgBlock().Header
	msg := wire.NewMsgHeaders()
	require.NoError(t, msg.AddBlockHeader(&header))
	sm.handleHeadersMsg(&headersMsg{headers: msg, peer: syncPeer})
	sm.lastProgressTime = time.Time{}
	sm.handleHeadersMsg(&headersMsg{headers: msg, peer: syncPeer})

	_, bestHeight := sm.chain.BestHeader()
	require.Equal(t, int32(1), bestHeight)
	require.True(t, sm.lastProgressTime.IsZero())
}

func TestInvalidBlockDoesNotRemainBestHeader(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	blocks := generateTestBlocks(t, &params, 3)
	blockMsg := blocks[0].MsgBlock()
	coinbase := blockMsg.Transactions[0]
	coinbase.TxOut[0].Value++
	blockMsg.Header.MerkleRoot = coinbase.TxHash()
	require.True(t, solveTestBlock(&blockMsg.Header, &params))
	block := btcutil.NewBlock(blockMsg)

	_, err := sm.chain.ProcessBlockHeader(
		&block.MsgBlock().Header, blockchain.BFNone, false,
	)
	require.NoError(t, err)
	header2 := blocks[1].MsgBlock().Header
	header2.PrevBlock = *block.Hash()
	require.True(t, solveTestBlock(&header2, &params))
	_, err = sm.chain.ProcessBlockHeader(&header2, blockchain.BFNone, false)
	require.NoError(t, err)
	header3 := blocks[2].MsgBlock().Header
	header3.PrevBlock = header2.BlockHash()
	require.True(t, solveTestBlock(&header3, &params))
	_, err = sm.chain.ProcessBlockHeader(&header3, blockchain.BFNone, false)
	require.NoError(t, err)

	_, _, err = sm.chain.ProcessBlock(block, blockchain.BFNone)
	require.Error(t, err)

	bestHash, bestHeight := sm.chain.BestHeader()
	require.Equal(t, int32(0), bestHeight)
	require.Equal(t, *params.GenesisHash, bestHash)

	_, err = sm.chain.ProcessBlockHeader(&header3, blockchain.BFNone, false)
	require.Error(t, err)
	bestHash, bestHeight = sm.chain.BestHeader()
	require.Equal(t, int32(0), bestHeight)
	require.Equal(t, *params.GenesisHash, bestHash)
}

func TestInvalidSideBranchCannotExtendHeaders(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	honest := generateTestBlocks(t, &params, 4)
	for _, block := range honest[:2] {
		_, _, err := sm.chain.ProcessBlock(block, blockchain.BFNone)
		require.NoError(t, err)
	}
	for _, block := range honest[2:] {
		_, err := sm.chain.ProcessBlockHeader(
			&block.MsgBlock().Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}

	templates := generateTestBlocks(t, &params, 5)
	fork := make([]*btcutil.Block, len(templates))
	for i, template := range templates {
		msg := template.MsgBlock()
		if i == 0 {
			msg.Transactions[0].TxOut[0].Value++
			msg.Header.MerkleRoot = msg.Transactions[0].TxHash()
		} else {
			msg.Header.PrevBlock = *fork[i-1].Hash()
		}
		require.True(t, solveTestBlock(&msg.Header, &params))
		fork[i] = btcutil.NewBlock(msg)
	}
	for _, block := range fork[:4] {
		_, err := sm.chain.ProcessBlockHeader(
			&block.MsgBlock().Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}
	for _, block := range fork[:2] {
		_, _, err := sm.chain.ProcessBlock(block, blockchain.BFNone)
		require.NoError(t, err)
	}
	_, _, err := sm.chain.ProcessBlock(fork[2], blockchain.BFNone)
	require.Error(t, err)

	_, err = sm.chain.ProcessBlockHeader(
		&fork[4].MsgBlock().Header, blockchain.BFNone, false,
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "known to be invalid")
	bestHash, bestHeight := sm.chain.BestHeader()
	require.Equal(t, int32(4), bestHeight)
	require.Equal(t, *honest[3].Hash(), bestHash)
}
