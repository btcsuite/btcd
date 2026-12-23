package netsync

import (
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestCheckpointDownloadWaitsForProvenHeader verifies that a sync peer cannot
// make the node download a low-work fork before reaching the next checkpoint.
func TestCheckpointDownloadWaitsForProvenHeader(t *testing.T) {
	params := chaincfg.RegressionNetParams
	honest := generateTestBlocks(t, &params, 4)
	params.Checkpoints = []chaincfg.Checkpoint{{
		Height: 3,
		Hash:   honest[2].Hash(),
	}}

	fork := generateTestBlocks(t, &params, 2)
	first := fork[0].MsgBlock()
	first.Transactions[0].TxOut[0].Value++
	first.Header.MerkleRoot = first.Transactions[0].TxHash()
	require.True(t, solveTestBlock(&first.Header, &params))
	fork[0] = btcutil.NewBlock(first)
	second := fork[1].MsgBlock()
	second.Header.PrevBlock = *fork[0].Hash()
	require.True(t, solveTestBlock(&second.Header, &params))
	fork[1] = btcutil.NewBlock(second)

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	withholder := startIBD(t, sm, 2)
	headers := wire.NewMsgHeaders()
	for _, block := range fork {
		require.NoError(t, headers.AddBlockHeader(&block.MsgBlock().Header))
	}
	sm.handleHeadersMsg(&headersMsg{headers: headers, peer: withholder})
	_, headerHeight := sm.chain.BestHeader()
	require.Equal(t, int32(2), headerHeight)
	require.Empty(t, sm.requestedBlocks,
		"unproven checkpoint fork must not download")

	replacement := newSyncCandidate(t, sm, 4)
	sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Minute)
	sm.handleStallSample()
	sm.handleDonePeerMsg(withholder)
	require.Same(t, replacement, sm.syncPeer)
	honestHeaders := wire.NewMsgHeaders()
	for _, block := range honest {
		require.NoError(t, honestHeaders.AddBlockHeader(&block.MsgBlock().Header))
	}
	sm.handleHeadersMsg(&headersMsg{headers: honestHeaders, peer: replacement})
	for _, block := range honest[:3] {
		require.Contains(t, sm.requestedBlocks, *block.Hash(),
			"proven checkpoint permits honest download")
	}
	require.NotContains(t, sm.requestedBlocks, *honest[3].Hash(),
		"the next batch must wait until the checkpoint connects")
	for _, block := range honest[:3] {
		sm.handleBlockMsg(&blockMsg{block: block, peer: replacement})
	}
	require.Contains(t, sm.requestedBlocks, *honest[3].Hash())
	sm.handleBlockMsg(&blockMsg{block: honest[3], peer: replacement})
	require.Equal(t, int32(4), sm.chain.BestSnapshot().Height)
}

// TestIntermediateCheckpointKeepsHeaderFirstSync verifies that an inventory
// announcement cannot bypass header-first sync between checkpoints.
func TestIntermediateCheckpointKeepsHeaderFirstSync(t *testing.T) {
	params := chaincfg.RegressionNetParams
	blocks := generateTestBlocks(t, &params, 6)
	params.Checkpoints = []chaincfg.Checkpoint{
		{Height: 3, Hash: blocks[2].Hash()},
		{Height: 5, Hash: blocks[4].Hash()},
		{Height: 6, Hash: blocks[5].Hash()},
	}

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	syncPeer := startIBD(t, sm, 3)
	firstHeaders := wire.NewMsgHeaders()
	for _, block := range blocks[:3] {
		require.NoError(t, firstHeaders.AddBlockHeader(
			&block.MsgBlock().Header))
	}
	sm.handleHeadersMsg(&headersMsg{headers: firstHeaders, peer: syncPeer})
	for _, block := range blocks[:3] {
		sm.handleBlockMsg(&blockMsg{block: block, peer: syncPeer})
	}
	require.Equal(t, int32(3), sm.chain.BestSnapshot().Height)
	require.False(t, sm.ibdMode,
		"the selected peer's header tip ends at the first checkpoint")

	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(
		wire.InvTypeWitnessBlock, blocks[3].Hash())))
	sm.handleInvMsg(&invMsg{inv: inv, peer: syncPeer})
	require.Empty(t, sm.requestedBlocks,
		"inventory must not bypass the next checkpoint")

	// The next headers can arrive before the blocks through height five.
	// Connecting that checkpoint must refill the download without more invs.
	for _, batch := range [][]*btcutil.Block{blocks[3:5], blocks[5:]} {
		headers := wire.NewMsgHeaders()
		for _, block := range batch {
			require.NoError(t, headers.AddBlockHeader(
				&block.MsgBlock().Header))
		}
		sm.handleHeadersMsg(&headersMsg{headers: headers, peer: syncPeer})
		require.Len(t, sm.requestedBlocks, 2)
	}
	for _, block := range blocks[3:] {
		require.Contains(t, sm.requestedBlocks, *block.Hash())
		sm.handleBlockMsg(&blockMsg{block: block, peer: syncPeer})
	}
	require.Equal(t, int32(6), sm.chain.BestSnapshot().Height)
	require.False(t, sm.ibdMode)
}

// TestCheckpointHeaderBatchContinuation verifies that an inventory-driven
// header request continues when a full batch ends before the next checkpoint.
func TestCheckpointHeaderBatchContinuation(t *testing.T) {
	params := chaincfg.RegressionNetParams
	blocks := generateTestBlocks(t, &params, 2002)
	fork := make([]*btcutil.Block, len(blocks))
	fork[0] = blocks[0]
	for i := 1; i < len(blocks); i++ {
		msg := &wire.MsgBlock{
			Header:       blocks[i].MsgBlock().Header,
			Transactions: blocks[i].MsgBlock().Transactions,
		}
		msg.Header.PrevBlock = *fork[i-1].Hash()
		if i == 1 {
			coinbase := createTestCoinbase(2, &params)
			coinbase.TxOut[0].Value++
			msg.Transactions = []*wire.MsgTx{coinbase}
			msg.Header.MerkleRoot = coinbase.TxHash()
		}
		require.True(t, solveTestBlock(&msg.Header, &params))
		fork[i] = btcutil.NewBlock(msg)
	}
	params.Checkpoints = []chaincfg.Checkpoint{
		{Height: 1, Hash: blocks[0].Hash()},
		{Height: 2002, Hash: fork[2001].Hash()},
	}
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	_, _, err := sm.chain.ProcessBlock(blocks[0], blockchain.BFNone)
	require.NoError(t, err)

	local, requests := checkpointPeer(t, sm, &params, 1)
	sm.syncPeer = local
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(
		wire.InvTypeWitnessBlock, blocks[1].Hash())))
	sm.handleInvMsg(&invMsg{inv: inv, peer: local})
	select {
	case <-requests:
	case <-time.After(3 * time.Second):
		t.Fatal("no getheaders after inventory announcement")
	}

	batch := wire.NewMsgHeaders()
	for _, block := range blocks[1:2001] {
		require.NoError(t, batch.AddBlockHeader(&block.MsgBlock().Header))
	}
	sm.handleHeadersMsg(&headersMsg{headers: batch, peer: local})
	select {
	case next := <-requests:
		require.NotEmpty(t, next.BlockLocatorHashes)
		require.Equal(t, *blocks[2000].Hash(),
			*next.BlockLocatorHashes[0])
	case <-time.After(3 * time.Second):
		t.Fatal("no getheaders after full header batch")
	}
	require.Empty(t, sm.requestedBlocks)

	// The peer switches to another branch that ties the best header's work.
	// A repeated best-header locator would suppress the next request.
	forkBatch := wire.NewMsgHeaders()
	for _, block := range fork[1:2001] {
		require.NoError(t, forkBatch.AddBlockHeader(&block.MsgBlock().Header))
	}
	sm.handleHeadersMsg(&headersMsg{headers: forkBatch, peer: local})
	select {
	case next := <-requests:
		require.NotEmpty(t, next.BlockLocatorHashes)
		require.Equal(t, *fork[2000].Hash(),
			*next.BlockLocatorHashes[0])
	case <-time.After(3 * time.Second):
		t.Fatal("no getheaders after lower-work header batch")
	}
	require.Empty(t, sm.requestedBlocks)

	lastHeader := wire.NewMsgHeaders()
	require.NoError(t, lastHeader.AddBlockHeader(
		&fork[2001].MsgBlock().Header))
	sm.handleHeadersMsg(&headersMsg{headers: lastHeader, peer: local})
	require.Contains(t, sm.requestedBlocks, *fork[1].Hash())
}

// checkpointPeer connects a loopback peer that records header requests.
func checkpointPeer(t *testing.T, sm *SyncManager, params *chaincfg.Params,
	height int32) (*peer.Peer, <-chan *wire.MsgGetHeaders) {

	t.Helper()
	requests := make(chan *wire.MsgGetHeaders, 2)
	config := &peer.Config{
		ChainParams:    params,
		AllowSelfConns: true,
		NewestBlock: func() (*chainhash.Hash, int32, error) {
			return params.GenesisHash, 0, nil
		},
	}
	local := peer.NewInboundPeer(config)
	remoteConfig := *config
	remoteConfig.Listeners.OnGetHeaders = func(_ *peer.Peer,
		msg *wire.MsgGetHeaders) {

		requests <- msg
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	remote, err := peer.NewOutboundPeer(
		&remoteConfig, listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(local.Disconnect)
	t.Cleanup(remote.Disconnect)
	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			local.AssociateConnection(conn)
		}
		accepted <- err
	}()
	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	remote.AssociateConnection(conn)
	require.NoError(t, <-accepted)
	require.Eventually(t, func() bool {
		return local.VerAckReceived() && remote.VerAckReceived()
	}, 3*time.Second, time.Millisecond)

	local.UpdateLastBlockHeight(height)
	sm.peerStates[local] = &peerSyncState{
		syncCandidate:   true,
		requestedTxns:   make(map[chainhash.Hash]struct{}),
		requestedBlocks: make(map[chainhash.Hash]struct{}),
	}
	return local, requests
}

// TestHeaderBatchCrossesCheckpoint checks that a peer with a stale advertised
// height can finish a download spanning two checkpoints.
func TestHeaderBatchCrossesCheckpoint(t *testing.T) {
	params := chaincfg.RegressionNetParams
	const count = wire.MaxBlockHeadersPerMsg + 1
	blocks := generateTestBlocks(t, &params, count)
	params.Checkpoints = []chaincfg.Checkpoint{
		{Height: 3, Hash: blocks[2].Hash()},
		{Height: count, Hash: blocks[count-1].Hash()},
	}
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	local, requests := checkpointPeer(t, sm, &params, 3)
	sm.startSync()
	require.Same(t, local, sm.syncPeer)
	select {
	case <-requests:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial header request")
	}

	batch := wire.NewMsgHeaders()
	for _, block := range blocks[:count-1] {
		require.NoError(t, batch.AddBlockHeader(&block.MsgBlock().Header))
	}
	sm.handleHeadersMsg(&headersMsg{headers: batch, peer: local})
	require.Len(t, sm.requestedBlocks, 3)
	for _, block := range blocks[:3] {
		require.Contains(t, sm.requestedBlocks, *block.Hash())
		sm.handleBlockMsg(&blockMsg{block: block, peer: local})
	}
	require.Equal(t, int32(3), sm.chain.BestSnapshot().Height)
	require.Empty(t, sm.requestedBlocks)
	select {
	case next := <-requests:
		require.NotEmpty(t, next.BlockLocatorHashes)
		require.Equal(t, *blocks[count-2].Hash(), *next.BlockLocatorHashes[0])
	case <-time.After(3 * time.Second):
		t.Fatal("no continuation after the first checkpoint")
	}

	last := wire.NewMsgHeaders()
	require.NoError(t, last.AddBlockHeader(&blocks[count-1].MsgBlock().Header))
	sm.handleHeadersMsg(&headersMsg{headers: last, peer: local})
	require.Len(t, sm.requestedBlocks, count-3)
	syncProcessBlocks(t, sm, local, blocks[3:], count)
}
