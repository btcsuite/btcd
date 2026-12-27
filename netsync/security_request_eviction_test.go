package netsync

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestPeerRequestCapKeepsGlobalCleanupComplete(t *testing.T) {
	for _, tc := range []struct {
		name    string
		invType wire.InvType
	}{
		{name: "block", invType: wire.InvTypeWitnessBlock},
		{name: "transaction", invType: wire.InvTypeWitnessTx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := chaincfg.RegressionNetParams
			sm, tearDown := makeMockSyncManager(t, &params)
			defer tearDown()
			peer := newSyncCandidate(t, sm, 0)
			state := sm.peerStates[peer]

			globalRequests := sm.requestedBlocks
			peerRequests := state.requestedBlocks
			limit := uint32(maxRequestedBlocks)
			if tc.invType == wire.InvTypeWitnessTx {
				globalRequests = sm.requestedTxns
				peerRequests = state.requestedTxns
				limit = uint32(maxRequestedTxns)
			}

			hashAt := func(n uint32) chainhash.Hash {
				var hash chainhash.Hash
				binary.LittleEndian.PutUint32(hash[:], n)
				return hash
			}
			for i := uint32(1); i <= limit; i++ {
				hash := hashAt(i)
				globalRequests[hash] = inFlightRequest{
					peer: peer, requestedAt: time.Now(),
				}
				peerRequests[hash] = struct{}{}
			}

			inv := wire.NewMsgInv()
			for i := uint32(1); i <= 32; i++ {
				hash := hashAt(limit + i)
				require.NoError(t, inv.AddInvVect(
					wire.NewInvVect(tc.invType, &hash),
				))
			}
			if tc.invType == wire.InvTypeWitnessTx {
				// The mock has no transaction pool, so start at the
				// request queue after the inventory lookup.
				state.requestQueue = inv.InvList
				inv = wire.NewMsgInv()
			}

			sm.handleInvMsg(&invMsg{inv: inv, peer: peer})
			originalRequests := 0
			for i := uint32(1); i <= limit; i++ {
				if _, ok := peerRequests[hashAt(i)]; ok {
					originalRequests++
				}
			}
			require.Equal(t, int(limit), originalRequests,
				"peer evicted an outstanding request")

			otherPeer := newSyncCandidate(t, sm, 0)
			otherState := sm.peerStates[otherPeer]
			otherHash := hashAt(limit + 33)
			otherState.requestQueue = []*wire.InvVect{
				wire.NewInvVect(tc.invType, &otherHash),
			}
			sm.handleInvMsg(&invMsg{
				inv: wire.NewMsgInv(), peer: otherPeer,
			})
			require.NotContains(t, globalRequests, otherHash,
				"full global request map evicted another peer's request")
			require.NotContains(t, otherState.requestedBlocks, otherHash)
			require.NotContains(t, otherState.requestedTxns, otherHash)

			sm.handleDonePeerMsg(peer)
			require.Len(t, globalRequests, 1,
				"only the deferred honest request should remain")
			require.Contains(t, globalRequests, otherHash)
			require.Same(t, otherPeer, globalRequests[otherHash].peer)
			require.Empty(t, peerRequests)
			for _, request := range globalRequests {
				require.NotSame(t, peer, request.peer)
			}
			if tc.invType == wire.InvTypeWitnessBlock {
				require.Equal(t, map[chainhash.Hash]struct{}{otherHash: {}},
					otherState.requestedBlocks)
				require.Empty(t, otherState.requestedTxns)
			} else {
				require.Equal(t, map[chainhash.Hash]struct{}{otherHash: {}},
					otherState.requestedTxns)
				require.Empty(t, otherState.requestedBlocks)
			}
		})
	}
}
