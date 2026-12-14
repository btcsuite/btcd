// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestFalseHeightPeersCannotSuppressCurrentTipInventory checks that advertised
// height alone cannot suppress honest inventory at a validated current tip.
func TestFalseHeightPeersCannotSuppressCurrentTipInventory(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	sm.txMemPool = mempool.New(&mempool.Config{})
	tip := addCurrentRegtestTip(t, sm, &params)
	_, err := sm.chain.ProcessBlockHeader(
		&tip.MsgBlock().Header, blockchain.BFNone, false,
	)
	require.NoError(t, err)
	_, headerHeight := sm.chain.BestHeader()
	require.Equal(t, int32(1), headerHeight)

	first := newSyncCandidate(t, sm, 2)
	sm.startSync()
	require.Same(t, first, sm.syncPeer)
	require.True(t, sm.ibdMode)
	honest := newSyncCandidate(t, sm, 1)
	second := newSyncCandidate(t, sm, 2)

	announce := func(seed byte) {
		blockHash := chainhash.Hash{seed}
		txHash := chainhash.Hash{seed + 1}
		inv := wire.NewMsgInv()
		require.NoError(t, inv.AddInvVect(wire.NewInvVect(
			wire.InvTypeWitnessBlock, &blockHash,
		)))
		require.NoError(t, inv.AddInvVect(wire.NewInvVect(
			wire.InvTypeWitnessTx, &txHash,
		)))
		sm.handleInvMsg(&invMsg{inv: inv, peer: honest})
		require.Contains(t, sm.peerStates[honest].requestedBlocks,
			blockHash)
		require.Contains(t, sm.peerStates[honest].requestedTxns,
			txHash)
	}
	announce(0x41)

	sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Minute)
	sm.handleStallSample()
	sm.handleDonePeerMsg(first)
	require.Same(t, second, sm.syncPeer)
	require.True(t, sm.ibdMode)
	announce(0x43)
}
