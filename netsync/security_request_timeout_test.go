// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestAtTipRequestTimeoutRetriesSecondAnnouncer checks that one peer cannot
// retain a block request after another peer has announced the same block.
func TestAtTipRequestTimeoutRetriesSecondAnnouncer(t *testing.T) {
	for _, emptyNotFound := range []bool{false, true} {
		t.Run(map[bool]string{false: "no_response", true: "empty_notfound"}[emptyNotFound],
			func(t *testing.T) {
				params := chaincfg.RegressionNetParams
				params.Checkpoints = nil
				sm, tearDown := makeMockSyncManager(t, &params)
				defer tearDown()
				addCurrentRegtestTip(t, sm, &params)

				withholder := newSyncCandidate(t, sm, 1)
				honest := newSyncCandidate(t, sm, 1)
				third := newSyncCandidate(t, sm, 1)
				hash := chainhash.Hash{0x51}
				inv := wire.NewMsgInv()
				require.NoError(t, inv.AddInvVect(
					wire.NewInvVect(wire.InvTypeWitnessBlock, &hash),
				))

				sm.handleInvMsg(&invMsg{inv: inv, peer: withholder})
				require.Contains(t, sm.peerStates[withholder].requestedBlocks, hash)
				sm.handleInvMsg(&invMsg{inv: inv, peer: honest})
				require.NotContains(t, sm.peerStates[honest].requestedBlocks, hash)
				sm.handleInvMsg(&invMsg{inv: inv, peer: third})
				require.Same(t, honest, sm.requestedBlocks[hash].backup)

				if emptyNotFound {
					sm.handleNotFoundMsg(&notFoundMsg{
						notFound: wire.NewMsgNotFound(),
						peer:     withholder,
					})
				}

				request := sm.requestedBlocks[hash]
				request.requestedAt = time.Now().Add(-maxRequestDuration - time.Minute)
				sm.requestedBlocks[hash] = request
				sm.handleStallSample()
				require.Contains(t, sm.peerStates[honest].requestedBlocks, hash,
					"request remained pinned after the first peer stalled")
			})
	}
}

// TestAtTipTransactionTimeoutRetriesSecondAnnouncer checks that an in-flight
// transaction becomes requestable from a second announcer after its owner
// stops responding.
func TestAtTipTransactionTimeoutRetriesSecondAnnouncer(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	sm.txMemPool = mempool.New(&mempool.Config{})

	withholder := newSyncCandidate(t, sm, 0)
	honest := newSyncCandidate(t, sm, 0)
	hash := chainhash.Hash{0x52}
	inv := wire.NewInvVect(wire.InvTypeWitnessTx, &hash)
	for _, peer := range []*peer.Peer{withholder, honest} {
		sm.peerStates[peer].requestQueue = []*wire.InvVect{inv}
		sm.handleInvMsg(&invMsg{
			inv: wire.NewMsgInv(), peer: peer,
		})
	}
	require.Contains(t, sm.peerStates[withholder].requestedTxns, hash)
	require.NotContains(t, sm.peerStates[honest].requestedTxns, hash)

	request := sm.requestedTxns[hash]
	request.requestedAt = time.Now().Add(-maxRequestDuration - time.Minute)
	sm.requestedTxns[hash] = request
	sm.handleStallSample()
	require.Contains(t, sm.peerStates[honest].requestedTxns, hash)
	require.Same(t, honest, sm.requestedTxns[hash].peer)
}

// TestRequestTimeoutWithoutBackupReleasesOwner verifies that an expired
// request does not remain pinned when no second peer announced it.
func TestRequestTimeoutWithoutBackupReleasesOwner(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	addCurrentRegtestTip(t, sm, &params)

	withholder := newSyncCandidate(t, sm, 1)
	hash := chainhash.Hash{0x53}
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(
		wire.NewInvVect(wire.InvTypeWitnessBlock, &hash),
	))
	sm.handleInvMsg(&invMsg{inv: inv, peer: withholder})
	require.Contains(t, sm.peerStates[withholder].requestedBlocks, hash)

	request := sm.requestedBlocks[hash]
	request.requestedAt = time.Now().Add(-maxRequestDuration - time.Minute)
	sm.requestedBlocks[hash] = request
	sm.handleStallSample()
	require.NotContains(t, sm.requestedBlocks, hash)
	require.NotContains(t, sm.peerStates[withholder].requestedBlocks, hash)
}

// TestRequestTimeoutSkipsDepartedBackup verifies that retry does not recreate
// a request owned by a peer after it leaves the sync manager.
func TestRequestTimeoutSkipsDepartedBackup(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	addCurrentRegtestTip(t, sm, &params)

	withholder := newSyncCandidate(t, sm, 1)
	honest := newSyncCandidate(t, sm, 1)
	hash := chainhash.Hash{0x54}
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(
		wire.NewInvVect(wire.InvTypeWitnessBlock, &hash),
	))
	sm.handleInvMsg(&invMsg{inv: inv, peer: withholder})
	sm.handleInvMsg(&invMsg{inv: inv, peer: honest})
	require.Same(t, honest, sm.requestedBlocks[hash].backup)
	sm.handleDonePeerMsg(honest)

	request := sm.requestedBlocks[hash]
	request.requestedAt = time.Now().Add(-maxRequestDuration - time.Minute)
	sm.requestedBlocks[hash] = request
	sm.handleStallSample()
	require.NotContains(t, sm.requestedBlocks, hash)
	require.NotContains(t, sm.peerStates[withholder].requestedBlocks, hash)
}

// TestOwnerLossRetriesSecondAnnouncer checks that a negative reply or peer
// departure reuses an earlier honest announcement without another inv.
func TestOwnerLossRetriesSecondAnnouncer(t *testing.T) {
	for _, invType := range []wire.InvType{
		wire.InvTypeWitnessBlock, wire.InvTypeWitnessTx,
	} {
		for _, notFound := range []bool{false, true} {
			name := "block"
			if invType == wire.InvTypeWitnessTx {
				name = "transaction"
			}
			if notFound {
				name += "_notfound"
			} else {
				name += "_disconnect"
			}
			t.Run(name, func(t *testing.T) {
				params := chaincfg.RegressionNetParams
				sm, tearDown := makeMockSyncManager(t, &params)
				defer tearDown()
				sm.txMemPool = mempool.New(&mempool.Config{})
				addCurrentRegtestTip(t, sm, &params)

				withholder := newSyncCandidate(t, sm, 1)
				honest := newSyncCandidate(t, sm, 1)
				hash := chainhash.Hash{0x55}
				inv := wire.NewInvVect(invType, &hash)
				announcement := wire.NewMsgInv()
				require.NoError(t, announcement.AddInvVect(inv))
				sm.handleInvMsg(&invMsg{
					inv: announcement, peer: withholder,
				})
				sm.handleInvMsg(&invMsg{
					inv: announcement, peer: honest,
				})

				requests := sm.requestedBlocks
				local := sm.peerStates[honest].requestedBlocks
				if invType == wire.InvTypeWitnessTx {
					requests = sm.requestedTxns
					local = sm.peerStates[honest].requestedTxns
				}
				require.Same(t, honest, requests[hash].backup)
				if notFound {
					response := wire.NewMsgNotFound()
					require.NoError(t, response.AddInvVect(inv))
					sm.handleNotFoundMsg(&notFoundMsg{
						notFound: response, peer: withholder,
					})
				} else {
					sm.handleDonePeerMsg(withholder)
				}
				require.Same(t, honest, requests[hash].peer)
				require.Contains(t, local, hash)
			})
		}
	}
}

// TestLateOwnerEventCannotDeleteReplacement checks request ownership after a
// stall sample releases a fresh request from the old sync peer.
func TestLateOwnerEventCannotDeleteReplacement(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	addCurrentRegtestTip(t, sm, &params)

	withholder := newSyncCandidate(t, sm, 1)
	honest := newSyncCandidate(t, sm, 1)
	hash := chainhash.Hash{0x56}
	inv := wire.NewInvVect(wire.InvTypeWitnessBlock, &hash)
	announcement := wire.NewMsgInv()
	require.NoError(t, announcement.AddInvVect(inv))
	sm.handleInvMsg(&invMsg{inv: announcement, peer: withholder})
	sm.handleInvMsg(&invMsg{inv: announcement, peer: honest})
	require.Same(t, withholder, sm.requestedBlocks[hash].peer)

	sm.syncPeer = withholder
	sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Minute)
	sm.handleStallSample()
	sm.handleInvMsg(&invMsg{inv: announcement, peer: honest})
	require.Same(t, honest, sm.requestedBlocks[hash].peer)

	response := wire.NewMsgNotFound()
	require.NoError(t, response.AddInvVect(inv))
	sm.handleNotFoundMsg(&notFoundMsg{
		notFound: response, peer: withholder,
	})
	require.Same(t, honest, sm.requestedBlocks[hash].peer)
	sm.handleDonePeerMsg(withholder)
	require.Same(t, honest, sm.requestedBlocks[hash].peer)
}

// TestDepartingBackupDoesNotDisplaceNextAnnouncer checks the window after a
// backup disconnects but before its done event removes it from peerStates.
func TestDepartingBackupDoesNotDisplaceNextAnnouncer(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	addCurrentRegtestTip(t, sm, &params)

	withholder := newSyncCandidate(t, sm, 1)
	departing := newSyncCandidate(t, sm, 1)
	honest := newSyncCandidate(t, sm, 1)
	hash := chainhash.Hash{0x57}
	inv := wire.NewInvVect(wire.InvTypeWitnessBlock, &hash)
	announcement := wire.NewMsgInv()
	require.NoError(t, announcement.AddInvVect(inv))
	sm.handleInvMsg(&invMsg{inv: announcement, peer: withholder})
	sm.handleInvMsg(&invMsg{inv: announcement, peer: departing})
	require.Same(t, departing, sm.requestedBlocks[hash].backup)
	departing.Disconnect()
	sm.handleInvMsg(&invMsg{inv: announcement, peer: honest})
	require.True(t, sm.requestedBlocks[hash].backup == honest,
		"a disconnected backup retained the second-announcer slot")

	response := wire.NewMsgNotFound()
	require.NoError(t, response.AddInvVect(inv))
	sm.handleNotFoundMsg(&notFoundMsg{
		notFound: response, peer: withholder,
	})
	require.True(t, sm.requestedBlocks[hash].peer == honest,
		"request was not retried from the live backup")
}
