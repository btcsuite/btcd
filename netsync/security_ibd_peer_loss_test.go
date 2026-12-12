package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestSyncPeerLossExitsIBDWhenAtTip(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	addCurrentRegtestTip(t, sm, &params)

	stalled := newSyncCandidate(t, sm, 2)
	sm.startSync()
	require.Same(t, stalled, sm.syncPeer)
	require.True(t, sm.ibdMode)
	sm.handleDonePeerMsg(stalled)
	require.Nil(t, sm.syncPeer)

	honest := newSyncCandidate(t, sm, 1)
	hash := chainhash.Hash{0x42}
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(
		wire.NewInvVect(wire.InvTypeWitnessBlock, &hash),
	))
	sm.handleInvMsg(&invMsg{inv: inv, peer: honest})
	require.Contains(t, sm.peerStates[honest].requestedBlocks, hash,
		"inventory from an honest peer was ignored after sync peer loss")
	require.False(t, sm.ibdMode)
}

func TestSyncPeerLossKeepsIBDForMissingHeaderBlocks(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	tip := addCurrentRegtestTip(t, sm, &params)

	coinbase := createTestCoinbase(2, &params)
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *tip.Hash(),
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  tip.MsgBlock().Header.Timestamp.Add(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))
	hash := header.BlockHash()

	stalled := startIBD(t, sm, 2)
	headers := wire.NewMsgHeaders()
	require.NoError(t, headers.AddBlockHeader(&header))
	sm.handleHeadersMsg(&headersMsg{headers: headers, peer: stalled})
	require.Same(t, stalled, sm.syncPeer)
	require.Contains(t, sm.peerStates[stalled].requestedBlocks, hash)
	sm.handleDonePeerMsg(stalled)
	require.Nil(t, sm.syncPeer)
	require.NotContains(t, sm.requestedBlocks, hash)

	withholder := newSyncCandidate(t, sm, 1)
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(
		wire.NewInvVect(wire.InvTypeWitnessBlock, &hash),
	))
	sm.handleInvMsg(&invMsg{inv: inv, peer: withholder})
	require.NotContains(t, sm.requestedBlocks, hash,
		"unselected peer pinned a missing header block")

	honest := newSyncCandidate(t, sm, 2)
	sm.startSync()
	require.Same(t, honest, sm.syncPeer)
	require.True(t, sm.peerStates[honest].invDrivenSync)
	require.NotContains(t, sm.peerStates[honest].requestedBlocks, hash)
	sm.handleInvMsg(&invMsg{inv: inv, peer: honest})
	require.Contains(t, sm.peerStates[honest].requestedBlocks, hash)
	require.NotContains(t, sm.peerStates[withholder].requestedBlocks, hash)
}

// TestBankedCheckpointBlocksCompleteAfterPeerLoss verifies that an honest
// replacement can finish a checkpoint batch supplied by a disconnected peer.
func TestBankedCheckpointBlocksCompleteAfterPeerLoss(t *testing.T) {
	params := chaincfg.RegressionNetParams
	blocks := generateTestBlocks(t, &params, 3)
	params.Checkpoints = []chaincfg.Checkpoint{{
		Height: 3,
		Hash:   blocks[2].Hash(),
	}}
	sm, tearDown := makeMockSyncManager(t, &params)
	t.Cleanup(tearDown)

	withholder := startIBD(t, sm, 3)
	honest := newSyncCandidate(t, sm, 3)
	headers := wire.NewMsgHeaders()
	for _, block := range blocks {
		require.NoError(t, headers.AddBlockHeader(
			&block.MsgBlock().Header,
		))
	}
	sm.handleHeadersMsg(&headersMsg{headers: headers, peer: withholder})
	require.Equal(t, int32(0), sm.chain.BestSnapshot().Height)
	require.Len(t, sm.requestedBlocks, 3)

	sm.handleDonePeerMsg(withholder)
	require.Same(t, honest, sm.syncPeer)
	require.Len(t, sm.requestedBlocks, 3)
	for _, block := range blocks {
		require.Contains(t, sm.peerStates[honest].requestedBlocks,
			*block.Hash())
		sm.handleBlockMsg(&blockMsg{block: block, peer: honest})
	}
	require.Equal(t, int32(3), sm.chain.BestSnapshot().Height)
	require.False(t, sm.peerStates[honest].invDrivenSync)
	require.False(t, sm.ibdMode)
}

// TestPreviouslyRequestedBlockAfterSyncPeerLoss verifies that an outstanding
// request from another peer can complete after no replacement is selected.
func TestPreviouslyRequestedBlockAfterSyncPeerLoss(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	blocks := generateTestBlocks(t, &params, 2)
	block := blocks[0]
	sm, tearDown := makeMockSyncManager(t, &params)
	t.Cleanup(tearDown)

	other := newSyncCandidate(t, sm, 0)
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(
		wire.InvTypeWitnessBlock, block.Hash(),
	)))
	sm.handleInvMsg(&invMsg{inv: inv, peer: other})
	require.Contains(t, sm.peerStates[other].requestedBlocks,
		*block.Hash())

	withholder := newSyncCandidate(t, sm, 1)
	sm.startSync()
	require.Same(t, withholder, sm.syncPeer)
	forkedHeader := block.MsgBlock().Header
	forkedHeader.MerkleRoot[0] ^= 1
	require.True(t, solveTestBlock(&forkedHeader, &params))
	headers := wire.NewMsgHeaders()
	require.NoError(t, headers.AddBlockHeader(&forkedHeader))
	sm.handleHeadersMsg(&headersMsg{headers: headers, peer: withholder})
	sm.handleDonePeerMsg(withholder)
	require.Nil(t, sm.syncPeer)
	require.True(t, sm.ibdMode)

	sm.handleBlockMsg(&blockMsg{block: block, peer: other})
	require.Equal(t, int32(1), sm.chain.BestSnapshot().Height)
	_, headerHeight := sm.chain.BestHeader()
	require.Equal(t, int32(1), headerHeight)
	require.Equal(t, int32(0), sm.chain.BestChainHeaderForkHeight())
	require.False(t, sm.ibdMode)
	require.Nil(t, sm.syncPeer)

	nextInv := wire.NewMsgInv()
	require.NoError(t, nextInv.AddInvVect(wire.NewInvVect(
		wire.InvTypeWitnessBlock, blocks[1].Hash(),
	)))
	sm.handleInvMsg(&invMsg{inv: nextInv, peer: other})
	require.Contains(t, sm.peerStates[other].requestedBlocks,
		*blocks[1].Hash())
	sm.handleBlockMsg(&blockMsg{block: blocks[1], peer: other})
	require.Equal(t, int32(2), sm.chain.BestSnapshot().Height)
	require.False(t, sm.ibdMode)
}

// TestActiveIBDBatchTimeout checks that a long batch can keep making progress
// and that a peer which stops delivering blocks still times out.
func TestActiveIBDBatchTimeout(t *testing.T) {
	for _, test := range []struct {
		name  string
		stops bool
	}{
		{name: "steady delivery"},
		{name: "stops after first block", stops: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			params := chaincfg.RegressionNetParams
			blocks := generateTestBlocks(t, &params, 12)
			sm, tearDown := makeMockSyncManager(t, &params)
			defer tearDown()
			peer := startIBD(t, sm, len(blocks))
			syncSendHeaders(t, sm, peer, blocks, len(blocks))

			// The requests were queued together more than one timeout ago.
			now := time.Now()
			for hash, req := range sm.requestedBlocks {
				req.requestedAt = now.Add(-maxRequestDuration - time.Minute)
				sm.requestedBlocks[hash] = req
			}
			sm.handleBlockMsg(&blockMsg{block: blocks[0], peer: peer})
			sm.handleStallSample()
			require.True(t, sm.peerAvailable(peer))
			require.Len(t, sm.requestedBlocks, len(blocks)-1)

			if test.stops {
				sm.expireRequests(time.Now().Add(maxRequestDuration + time.Second))
				require.False(t, sm.peerAvailable(peer))
				require.Empty(t, sm.requestedBlocks)
				return
			}
			syncProcessBlocks(t, sm, peer, blocks[1:], len(blocks))
		})
	}
}

// TestExpiredIBDBlockRequestRotatesSyncPeer checks that a peer which stops
// serving a requested header block cannot retain the sync slot indefinitely.
func TestExpiredIBDBlockRequestRotatesSyncPeer(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	tip := addCurrentRegtestTip(t, sm, &params)

	coinbase := createTestCoinbase(2, &params)
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *tip.Hash(),
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  tip.MsgBlock().Header.Timestamp.Add(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))
	hash := header.BlockHash()

	withholder := startIBD(t, sm, 2)
	headers := wire.NewMsgHeaders()
	require.NoError(t, headers.AddBlockHeader(&header))
	sm.handleHeadersMsg(&headersMsg{headers: headers, peer: withholder})
	require.Same(t, withholder, sm.syncPeer)
	require.Contains(t, sm.peerStates[withholder].requestedBlocks, hash)
	honest := newSyncCandidate(t, sm, 2)

	request := sm.requestedBlocks[hash]
	request.requestedAt = time.Now().Add(-maxRequestDuration - time.Minute)
	sm.requestedBlocks[hash] = request
	sm.lastProgressTime = time.Now()
	sm.handleStallSample()
	select {
	case <-withholder.Done():
	default:
		t.Fatal("expired sync peer was not disconnected")
	}
	sm.handleDonePeerMsg(withholder)
	require.Same(t, honest, sm.syncPeer)
	require.True(t, sm.peerStates[honest].invDrivenSync)
	require.NotContains(t, sm.peerStates[honest].requestedBlocks, hash)
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(
		wire.NewInvVect(wire.InvTypeWitnessBlock, &hash),
	))
	sm.handleInvMsg(&invMsg{inv: inv, peer: honest})
	require.Contains(t, sm.peerStates[honest].requestedBlocks, hash)
}

func addCurrentRegtestTip(t *testing.T, sm *SyncManager,
	params *chaincfg.Params) *btcutil.Block {

	t.Helper()
	coinbase := createTestCoinbase(1, params)
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  time.Now().Truncate(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, params))
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header:       header,
		Transactions: []*wire.MsgTx{coinbase},
	})
	_, _, err := sm.chain.ProcessBlock(block, blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, sm.chain.IsCurrent())
	return block
}
