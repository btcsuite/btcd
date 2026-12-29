package netsync

import (
	"encoding/binary"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// TestRequestSchedulerEventTraces varies production scheduling and lifecycle
// calls, then replays normalized ownership and queue state. Request timestamps
// are excluded because expiry is driven strictly beyond every request deadline.
func TestRequestSchedulerEventTraces(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ops := rapid.SliceOfN(rapid.Uint32Range(0, 767), 0, 64).Draw(rt, "events")
		var reference []string
		for replay := 0; replay < 2; replay++ {
			params := chaincfg.RegressionNetParams
			sm, cleanup := makeMockSyncManager(t, &params)
			addCurrentRegtestTip(t, sm, &params)
			peers := make([]*peerpkg.Peer, 3)
			for i := range peers {
				peers[i] = newSyncCandidate(t, sm, 1)
			}
			var snapshots []string
			snapshot := func() string {
				var rows []string
				for kind, requests := range []map[chainhash.Hash]inFlightRequest{sm.requestedBlocks, sm.requestedTxns} {
					require.LessOrEqual(rt, len(requests), wire.MaxInvPerMsg)
					for hash, request := range requests {
						owner := -1
						for i, p := range peers {
							if request.peer == p {
								owner = i
							}
						}
						require.GreaterOrEqual(rt, owner, 0)
						state := sm.peerStates[request.peer]
						require.NotNil(rt, state)
						local := state.requestedBlocks
						if kind == 1 {
							local = state.requestedTxns
						}
						require.Contains(rt, local, hash)
						rows = append(rows, fmt.Sprintf("owned/%d/%d/%d", kind, binary.LittleEndian.Uint32(hash[:]), owner))
					}
				}
				for i, p := range peers {
					state := sm.peerStates[p]
					if state == nil {
						continue
					}
					for kind, local := range []map[chainhash.Hash]struct{}{state.requestedBlocks, state.requestedTxns} {
						global := sm.requestedBlocks
						if kind == 1 {
							global = sm.requestedTxns
						}
						for h := range local {
							require.Same(rt, p, global[h].peer)
						}
						for n, iv := range state.pending[kind] {
							require.Contains(rt, state.pendingSet, wire.InvVect{Type: wire.InvType(kind), Hash: iv.Hash})
							rows = append(rows, fmt.Sprintf("pending/%d/%d/%d/%d", i, kind, n, binary.LittleEndian.Uint32(iv.Hash[:])))
						}
					}
					require.Equal(rt, len(state.pendingSet), len(state.pending[0])+len(state.pending[1]))
					require.LessOrEqual(rt, len(state.pendingSet), wire.MaxInvPerMsg)
				}
				for n, p := range sm.requestPeers {
					for i, candidate := range peers {
						if p == candidate {
							rows = append(rows, fmt.Sprintf("rotation/%d/%d", n, i))
						}
					}
				}
				sort.Strings(rows)
				return fmt.Sprint(rows)
			}
			for _, op := range ops {
				p := peers[(op/16)%3]
				if sm.peerStates[p] == nil {
					snapshots = append(snapshots, snapshot())
					continue
				}
				kind := wire.InvTypeWitnessBlock
				if op&8 != 0 {
					kind = wire.InvTypeWitnessTx
				}
				hash := schedulerHash(100001 + (op/48)%8)
				iv := wire.NewInvVect(kind, &hash)
				switch op % 8 {
				case 0, 1, 2, 3:
					sm.enqueueRequest(p, iv)
					sm.drainRequests()
				case 4:
					response := wire.NewMsgNotFound()
					require.NoError(rt, response.AddInvVect(iv))
					sm.handleNotFoundMsg(&notFoundMsg{notFound: response, peer: p})
				case 5:
					sm.expireRequests(time.Now().Add(maxRequestDuration + time.Second))
				case 6:
					sm.claimRequest(p, iv)
				case 7:
					p.Disconnect()
					sm.handleDonePeerMsg(p)
				}
				snapshots = append(snapshots, snapshot())
			}
			// Heal releases timed-out ownership. It never reconnects or resets peers.
			sm.expireRequests(time.Now().Add(maxRequestDuration + time.Second))
			for _, state := range sm.peerStates {
				require.Empty(rt, state.pendingSet)
			}
			snapshots = append(snapshots, snapshot())
			if replay == 0 {
				reference = snapshots
			} else {
				require.Equal(rt, reference, snapshots)
			}
			cleanup()
		}
	})
}
