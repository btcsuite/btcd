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
