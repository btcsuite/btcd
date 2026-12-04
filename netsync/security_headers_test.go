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

func TestHeaderOnlyForkUsesHonestPeerInventory(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	tip := addCurrentRegtestTip(t, sm, &params)
	_, err := sm.chain.ProcessBlockHeader(
		&tip.MsgBlock().Header, blockchain.BFNone, false,
	)
	require.NoError(t, err)
	require.False(t, sm.ibdMode)

	attacker := newSyncCandidate(t, sm, 1)
	forged := wire.NewMsgHeaders()
	forgedPrev := *tip.Hash()
	honestPrev := *tip.Hash()
	forgedHashes := make([]chainhash.Hash, 0, 6)
	honestBlocks := make([]*btcutil.Block, 0, 6)
	for height := int32(2); height <= 7; height++ {
		coinbase := createTestCoinbase(height, &params)
		timestamp := tip.MsgBlock().Header.Timestamp.Add(
			time.Duration(height-1) * time.Second,
		)
		forgedHeader := wire.BlockHeader{
			Version:    4,
			PrevBlock:  forgedPrev,
			MerkleRoot: coinbase.TxHash(),
			Timestamp:  timestamp,
			Bits:       params.PowLimitBits,
		}
		require.True(t, solveTestBlock(&forgedHeader, &params))
		require.NoError(t, forged.AddBlockHeader(&forgedHeader))
		forgedPrev = forgedHeader.BlockHash()
		forgedHashes = append(forgedHashes, forgedPrev)

		coinbase.TxOut[0].Value--
		honestHeader := forgedHeader
		honestHeader.PrevBlock = honestPrev
		honestHeader.MerkleRoot = coinbase.TxHash()
		require.True(t, solveTestBlock(&honestHeader, &params))
		honestPrev = honestHeader.BlockHash()
		honestBlocks = append(honestBlocks, btcutil.NewBlock(
			&wire.MsgBlock{
				Header:       honestHeader,
				Transactions: []*wire.MsgTx{coinbase},
			},
		))
	}

	sm.handleHeadersMsg(&headersMsg{headers: forged, peer: attacker})
	bestHash, bestHeight := sm.chain.BestHeader()
	require.Equal(t, int32(7), bestHeight)
	require.Equal(t, forgedHashes[5], bestHash)
	require.Len(t, sm.requestedBlocks, 6)
	sm.handleDonePeerMsg(attacker)
	require.Empty(t, sm.requestedBlocks)

	getBlocks := make(chan *wire.MsgGetBlocks, 2)
	getData := make(chan *wire.MsgGetData, 2)
	config := &peer.Config{
		ChainParams:    &params,
		AllowSelfConns: true,
		NewestBlock: func() (*chainhash.Hash, int32, error) {
			return tip.Hash(), 1, nil
		},
	}
	honestPeer := peer.NewInboundPeer(config)
	remoteConfig := *config
	remoteConfig.Listeners.OnGetBlocks = func(_ *peer.Peer,
		msg *wire.MsgGetBlocks) {

		getBlocks <- msg
	}
	remoteConfig.Listeners.OnGetData = func(_ *peer.Peer,
		msg *wire.MsgGetData) {

		getData <- msg
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	remote, err := peer.NewOutboundPeer(
		&remoteConfig, listener.Addr().String(),
	)
	require.NoError(t, err)
	defer honestPeer.Disconnect()
	defer remote.Disconnect()
	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			honestPeer.AssociateConnection(conn)
		}
		accepted <- err
	}()
	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	remote.AssociateConnection(conn)
	require.NoError(t, <-accepted)
	require.Eventually(t, func() bool {
		return honestPeer.VerAckReceived() && remote.VerAckReceived()
	}, 3*time.Second, time.Millisecond)
	honestPeer.UpdateLastBlockHeight(5)
	sm.peerStates[honestPeer] = &peerSyncState{
		syncCandidate:   true,
		requestedTxns:   make(map[chainhash.Hash]struct{}),
		requestedBlocks: make(map[chainhash.Hash]struct{}),
	}
	sm.startSync()
	require.Same(t, honestPeer, sm.syncPeer)
	require.Empty(t, sm.peerStates[honestPeer].requestedBlocks)
	require.True(t, sm.peerStates[honestPeer].invDrivenSync)
	select {
	case request := <-getBlocks:
		require.NotEmpty(t, request.BlockLocatorHashes)
		require.Equal(t, *tip.Hash(), *request.BlockLocatorHashes[0])
	case <-time.After(3 * time.Second):
		t.Fatal("no getblocks request to the honest peer")
	}
	inv := wire.NewMsgInv()
	for _, block := range honestBlocks[:2] {
		require.NoError(t, inv.AddInvVect(wire.NewInvVect(
			wire.InvTypeWitnessBlock, block.Hash(),
		)))
	}
	sm.handleInvMsg(&invMsg{inv: inv, peer: honestPeer})
	select {
	case request := <-getData:
		require.Len(t, request.InvList, 2)
		for i, block := range honestBlocks[:2] {
			require.Equal(t, *block.Hash(), request.InvList[i].Hash)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no getdata request for honest inventory")
	}
	for _, hash := range forgedHashes {
		require.NotContains(t, sm.peerStates[honestPeer].requestedBlocks, hash)
	}
	for _, block := range honestBlocks[:2] {
		require.Contains(t, sm.peerStates[honestPeer].requestedBlocks,
			*block.Hash())
		sm.handleBlockMsg(&blockMsg{block: block, peer: honestPeer})
	}
	require.Equal(t, int32(3), sm.chain.BestSnapshot().Height)
	require.True(t, sm.ibdMode)
	select {
	case request := <-getBlocks:
		require.NotEmpty(t, request.BlockLocatorHashes)
		require.Equal(t, *honestBlocks[1].Hash(),
			*request.BlockLocatorHashes[0])
	case <-time.After(3 * time.Second):
		t.Fatal("no continuation request for honest blocks")
	}
	moreInv := wire.NewMsgInv()
	for _, block := range honestBlocks[2:4] {
		require.NoError(t, moreInv.AddInvVect(wire.NewInvVect(
			wire.InvTypeWitnessBlock, block.Hash(),
		)))
	}
	sm.handleInvMsg(&invMsg{inv: moreInv, peer: honestPeer})
	select {
	case request := <-getData:
		require.Len(t, request.InvList, 2)
		for i, block := range honestBlocks[2:4] {
			require.Equal(t, *block.Hash(), request.InvList[i].Hash)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no getdata request for continued honest inventory")
	}
	for _, block := range honestBlocks[2:4] {
		sm.handleBlockMsg(&blockMsg{block: block, peer: honestPeer})
	}
	require.Equal(t, int32(5), sm.chain.BestSnapshot().Height)
	require.False(t, sm.ibdMode)
	headerAnnouncement := wire.NewMsgHeaders()
	require.NoError(t, headerAnnouncement.AddBlockHeader(
		&honestBlocks[4].MsgBlock().Header,
	))
	sm.handleHeadersMsg(&headersMsg{
		headers: headerAnnouncement, peer: honestPeer,
	})
	require.Empty(t, sm.peerStates[honestPeer].requestedBlocks)
	select {
	case request := <-getBlocks:
		require.NotEmpty(t, request.BlockLocatorHashes)
		require.Equal(t, *honestBlocks[3].Hash(),
			*request.BlockLocatorHashes[0])
	case <-time.After(3 * time.Second):
		t.Fatal("no branch request after the honest peer announced a header")
	}
	finalInv := wire.NewMsgInv()
	require.NoError(t, finalInv.AddInvVect(wire.NewInvVect(
		wire.InvTypeWitnessBlock, honestBlocks[4].Hash(),
	)))
	sm.handleInvMsg(&invMsg{inv: finalInv, peer: honestPeer})
	select {
	case request := <-getData:
		require.Len(t, request.InvList, 1)
		require.Equal(t, *honestBlocks[4].Hash(),
			request.InvList[0].Hash)
	case <-time.After(3 * time.Second):
		t.Fatal("no getdata request for the newly announced honest block")
	}
	sm.handleBlockMsg(&blockMsg{
		block: honestBlocks[4], peer: honestPeer,
	})
	require.Equal(t, int32(6), sm.chain.BestSnapshot().Height)
	require.False(t, sm.ibdMode)
}

func TestInvalidHeaderSuffixUpdatesHeaderSource(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	tip := addCurrentRegtestTip(t, sm, &params)
	oldSource := newSyncCandidate(t, sm, 3)
	coinbase := createTestCoinbase(2, &params)
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *tip.Hash(),
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  tip.MsgBlock().Header.Timestamp.Add(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header: header, Transactions: []*wire.MsgTx{coinbase},
	})
	initialHeaders := wire.NewMsgHeaders()
	require.NoError(t, initialHeaders.AddBlockHeader(&header))
	sm.handleHeadersMsg(&headersMsg{
		headers: initialHeaders, peer: oldSource,
	})
	sm.handleBlockMsg(&blockMsg{block: block, peer: oldSource})
	require.Equal(t, int32(2), sm.chain.BestSnapshot().Height)
	require.True(t, sm.headerSource == oldSource,
		"the first header source was not recorded")

	attacker := newSyncCandidate(t, sm, 3)
	coinbase3 := createTestCoinbase(3, &params)
	valid := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *block.Hash(),
		MerkleRoot: coinbase3.TxHash(),
		Timestamp:  header.Timestamp.Add(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&valid, &params))
	invalid := valid
	invalid.PrevBlock = valid.BlockHash()
	invalid.Timestamp = invalid.Timestamp.Add(time.Second)
	invalid.Bits = 0
	malformedHeaders := wire.NewMsgHeaders()
	require.NoError(t, malformedHeaders.AddBlockHeader(&valid))
	require.NoError(t, malformedHeaders.AddBlockHeader(&invalid))
	sm.handleHeadersMsg(&headersMsg{
		headers: malformedHeaders, peer: attacker,
	})
	bestHash, bestHeight := sm.chain.BestHeader()
	require.Equal(t, int32(3), bestHeight)
	require.Equal(t, valid.BlockHash(), bestHash)
	require.True(t, sm.headerSource == attacker,
		"the accepted prefix must change header source")
	sm.handleDonePeerMsg(attacker)

	sm.startSync()
	require.Same(t, oldSource, sm.syncPeer)
	require.NotContains(t, sm.peerStates[oldSource].requestedBlocks,
		valid.BlockHash())
	require.True(t, sm.peerStates[oldSource].invDrivenSync)
}

func TestInvDrivenSyncContinuesAtAdvertisedHeight(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	blocks := generateTestBlocks(t, &params, wire.MaxBlocksPerMsg+1)
	for _, block := range blocks {
		_, err := sm.chain.ProcessBlockHeader(
			&block.MsgBlock().Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}
	selected := newSyncCandidate(t, sm, wire.MaxBlocksPerMsg/2)
	sm.startSync()
	require.Same(t, selected, sm.syncPeer)
	require.True(t, sm.peerStates[selected].invDrivenSync)

	inv := wire.NewMsgInv()
	for _, block := range blocks[:wire.MaxBlocksPerMsg] {
		require.NoError(t, inv.AddInvVect(wire.NewInvVect(
			wire.InvTypeWitnessBlock, block.Hash(),
		)))
	}
	sm.handleInvMsg(&invMsg{inv: inv, peer: selected})
	require.Len(t, sm.peerStates[selected].requestedBlocks,
		wire.MaxBlocksPerMsg)
	for i, block := range blocks[:wire.MaxBlocksPerMsg] {
		sm.handleBlockMsg(&blockMsg{block: block, peer: selected})
		if i == wire.MaxBlocksPerMsg/2-1 {
			require.True(t, sm.ibdMode,
				"in-flight inventory remains beyond the advertised height")
		}
	}
	require.Equal(t, int32(wire.MaxBlocksPerMsg),
		sm.chain.BestSnapshot().Height)
	require.Empty(t, sm.peerStates[selected].requestedBlocks)
	require.False(t, sm.ibdMode,
		"a full batch at the advertised height may be the peer's tip")
	require.Nil(t, sm.syncPeer)
	require.True(t, sm.peerStates[selected].invDrivenSync,
		"a later inventory reply can resume the download")
	require.Nil(t, sm.peerStates[selected].lastInvBlock)

	other := newSyncCandidate(t, sm, wire.MaxBlocksPerMsg)
	otherHash := chainhash.Hash{0x78}
	otherInv := wire.NewMsgInv()
	require.NoError(t, otherInv.AddInvVect(wire.NewInvVect(
		wire.InvTypeWitnessBlock, &otherHash,
	)))
	sm.handleInvMsg(&invMsg{inv: otherInv, peer: other})
	require.Contains(t, sm.peerStates[other].requestedBlocks, otherHash,
		"ordinary inventory must remain available while continuation is pending")
	sm.handleDonePeerMsg(other)

	continuation := wire.NewMsgInv()
	require.NoError(t, continuation.AddInvVect(wire.NewInvVect(
		wire.InvTypeWitnessBlock, blocks[wire.MaxBlocksPerMsg].Hash(),
	)))
	sm.handleInvMsg(&invMsg{inv: continuation, peer: selected})
	require.Same(t, selected, sm.syncPeer)
	require.True(t, sm.ibdMode)
	require.Contains(t, sm.peerStates[selected].requestedBlocks,
		*blocks[wire.MaxBlocksPerMsg].Hash())
	sm.handleBlockMsg(&blockMsg{
		block: blocks[wire.MaxBlocksPerMsg], peer: selected,
	})
	require.Equal(t, int32(wire.MaxBlocksPerMsg+1),
		sm.chain.BestSnapshot().Height)
	require.False(t, sm.ibdMode)
	require.Nil(t, sm.syncPeer)
	require.False(t, sm.peerStates[selected].invDrivenSync)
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
