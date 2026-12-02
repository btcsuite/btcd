package netsync

import (
	"encoding/binary"
	"testing"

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
				globalRequests[hash] = struct{}{}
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
			sm.handleDonePeerMsg(peer)
			require.Zero(t, len(globalRequests),
				"disconnected peer left requests pinned globally")
		})
	}
}
