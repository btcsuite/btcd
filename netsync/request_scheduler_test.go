package netsync

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func schedulerHash(n uint32) chainhash.Hash {
	var hash chainhash.Hash
	binary.LittleEndian.PutUint32(hash[:], n)
	return hash
}

// TestRequestSchedulerRotatesOnPartialRelease checks persistent rotation across
// individual resource releases and an identical replay of the same actions.
func TestRequestSchedulerRotatesOnPartialRelease(t *testing.T) {
	var reference []int
	for run := 0; run < 2; run++ {
		params := chaincfg.RegressionNetParams
		sm, cleanup := makeMockSyncManager(t, &params)
		// One peer fills every slot in this test.
		sm.peerRequestLimit = wire.MaxInvPerMsg
		owner := newSyncCandidate(t, sm, 0)
		a := newSyncCandidate(t, sm, 0)
		b := newSyncCandidate(t, sm, 0)
		// Fill through the common production admission function.
		for i := uint32(1); i <= maxRequestedBlocks; i++ {
			h := schedulerHash(i)
			claimed, _ := sm.claimRequest(owner, wire.NewInvVect(wire.InvTypeWitnessBlock, &h))
			require.True(t, claimed)
		}
		for i := uint32(0); i < 4; i++ {
			ah, bh := schedulerHash(100001+i), schedulerHash(200001+i)
			sm.enqueueRequest(a, wire.NewInvVect(wire.InvTypeWitnessBlock, &ah))
			sm.enqueueRequest(b, wire.NewInvVect(wire.InvTypeWitnessBlock, &bh))
		}
		sm.drainRequests()
		require.Empty(t, sm.peerStates[a].requestedBlocks)
		require.Empty(t, sm.peerStates[b].requestedBlocks)
		var trace []int
		for release := uint32(1); release <= 8; release++ {
			h := schedulerHash(release)
			response := wire.NewMsgNotFound()
			require.NoError(t, response.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessBlock, &h)))
			before := len(sm.peerStates[a].requestedBlocks)
			sm.handleNotFoundMsg(&notFoundMsg{notFound: response, peer: owner})
			require.Len(t, sm.requestedBlocks, maxRequestedBlocks)
			if len(sm.peerStates[a].requestedBlocks) > before {
				trace = append(trace, 0)
			} else {
				trace = append(trace, 1)
			}
		}
		require.Equal(t, []int{0, 1, 0, 1, 0, 1, 0, 1}, trace)
		require.Len(t, sm.peerStates[a].requestedBlocks, 4)
		require.Len(t, sm.peerStates[b].requestedBlocks, 4)
		if run == 0 {
			reference = trace
		} else {
			require.Equal(t, reference, trace)
		}
		cleanup()
	}
}

// TestRequestSchedulerSeparatesResourceKinds checks that blocked block work
// does not prevent a pending transaction from using its separate resource pool.
func TestRequestSchedulerSeparatesResourceKinds(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, cleanup := makeMockSyncManager(t, &params)
	defer cleanup()
	// One peer fills every slot in this test.
	sm.peerRequestLimit = wire.MaxInvPerMsg
	owner := newSyncCandidate(t, sm, 0)
	honest := newSyncCandidate(t, sm, 0)
	for i := uint32(1); i <= maxRequestedBlocks; i++ {
		h := schedulerHash(i)
		claimed, _ := sm.claimRequest(owner, wire.NewInvVect(wire.InvTypeWitnessBlock, &h))
		require.True(t, claimed)
	}
	blockHash, txHash := schedulerHash(100001), schedulerHash(100002)
	sm.enqueueRequest(honest, wire.NewInvVect(wire.InvTypeWitnessBlock, &blockHash))
	sm.enqueueRequest(honest, wire.NewInvVect(wire.InvTypeWitnessTx, &txHash))
	sm.drainRequests()
	require.NotContains(t, sm.requestedBlocks, blockHash)
	require.Same(t, honest, sm.requestedTxns[txHash].peer)
	require.Len(t, sm.peerStates[honest].pendingSet, 1)
	require.Len(t, sm.peerStates[honest].pending[0], 1)
	require.Empty(t, sm.peerStates[honest].pending[1])
}

// TestRequestSchedulerPendingBoundAndDedup checks exact finite overflow and
// normalized witness/stripped dedup without depending on remote behavior.
func TestRequestSchedulerPendingBoundAndDedup(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, cleanup := makeMockSyncManager(t, &params)
	defer cleanup()
	p := newSyncCandidate(t, sm, 0)
	for i := uint32(1); i <= wire.MaxInvPerMsg+10; i++ {
		h := schedulerHash(i)
		sm.enqueueRequest(p, wire.NewInvVect(wire.InvTypeBlock, &h))
		sm.enqueueRequest(p, wire.NewInvVect(wire.InvTypeWitnessBlock, &h))
	}
	state := sm.peerStates[p]
	require.Len(t, state.pendingSet, wire.MaxInvPerMsg)
	require.Len(t, state.pending[0], wire.MaxInvPerMsg)
	require.Empty(t, state.pending[1])
	require.Len(t, sm.requestPeers, 1)
	require.Equal(t, schedulerHash(1), state.pending[0][0].Hash)
	require.Equal(t, schedulerHash(wire.MaxInvPerMsg), state.pending[0][wire.MaxInvPerMsg-1].Hash)
}

// TestRequestSchedulerRetiresConnectedBlock checks delayed inventory against
// real chain acceptance while the request budget remains completely occupied.
func TestRequestSchedulerRetiresConnectedBlock(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, cleanup := makeMockSyncManager(t, &params)
	defer cleanup()
	// One peer fills every slot in this test.
	sm.peerRequestLimit = wire.MaxInvPerMsg
	tip := addCurrentRegtestTip(t, sm, &params)
	owner := newSyncCandidate(t, sm, 1)
	waiting := newSyncCandidate(t, sm, 1)
	block := buildMaturedBlockWithTx(t, 2, tip.Hash(), tip.MsgBlock().Header.Timestamp.Add(time.Second), &params)
	for i := uint32(1); i <= maxRequestedBlocks; i++ {
		h := schedulerHash(i)
		claimed, _ := sm.claimRequest(owner, wire.NewInvVect(wire.InvTypeWitnessBlock, &h))
		require.True(t, claimed)
	}
	sm.enqueueRequest(waiting, wire.NewInvVect(wire.InvTypeWitnessBlock, block.Hash()))
	sm.drainRequests()
	require.Len(t, sm.peerStates[waiting].pendingSet, 1)
	// The production RPC processing path can connect a block independently of
	// the peer request budget. Use its real chain entry point here.
	_, _, err := sm.chain.ProcessBlock(block, blockchain.BFNone)
	require.NoError(t, err)
	sm.drainRequests()
	require.Empty(t, sm.peerStates[waiting].pendingSet)
	require.Empty(t, sm.peerStates[waiting].requestedBlocks)
	require.NotContains(t, sm.requestedBlocks, *block.Hash())
	require.Len(t, sm.requestedBlocks, maxRequestedBlocks)
}

// TestRequestSchedulerRetiresOtherPeerBlock exercises a valid requested block
// response while a scheduler fixture still contains that inventory from a peer.
func TestRequestSchedulerRetiresOtherPeerBlock(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, cleanup := makeMockSyncManager(t, &params)
	defer cleanup()
	tip := addCurrentRegtestTip(t, sm, &params)
	serving := newSyncCandidate(t, sm, 1)
	waiting := newSyncCandidate(t, sm, 1)
	block := buildMaturedBlockWithTx(t, 2, tip.Hash(), tip.MsgBlock().Header.Timestamp.Add(time.Second), &params)
	claimed, _ := sm.claimRequest(serving, wire.NewInvVect(wire.InvTypeWitnessBlock, block.Hash()))
	require.True(t, claimed)
	// This explicitly controls the scheduler boundary before it drains. It is
	// a unit fixture, not a claim about an observed concurrent wire schedule.
	sm.enqueueRequest(waiting, wire.NewInvVect(wire.InvTypeWitnessBlock, block.Hash()))
	sm.handleBlockMsg(&blockMsg{block: block, peer: serving})
	require.Equal(t, int32(2), sm.chain.BestSnapshot().Height)
	require.Empty(t, sm.peerStates[waiting].pendingSet)
	require.Empty(t, sm.peerStates[waiting].requestedBlocks)
	require.Empty(t, sm.requestedBlocks)
}

// TestRequestSchedulerRetiresAcceptedTransaction covers unsolicited acceptance
// of a delayed transaction while another peer still occupies all request slots.
func TestRequestSchedulerRetiresAcceptedTransaction(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, chain, pool, _, cleanup := setupMempoolSyncManager(t, &params, noopPeerNotifier{})
	defer cleanup()
	// One peer fills every slot in this test.
	sm.peerRequestLimit = wire.MaxInvPerMsg
	_, tx := setupMaturedSpendChain(t, chain, &params, time.Now().Add(-time.Hour).Truncate(time.Second))
	owner := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	waiting := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	serving := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	for i := uint32(1); i <= maxRequestedTxns; i++ {
		h := schedulerHash(i)
		claimed, _ := sm.claimRequest(owner, wire.NewInvVect(wire.InvTypeWitnessTx, &h))
		require.True(t, claimed)
	}
	hash := tx.TxHash()
	sm.enqueueRequest(waiting, wire.NewInvVect(wire.InvTypeWitnessTx, &hash))
	sm.drainRequests()
	require.Len(t, sm.peerStates[waiting].pendingSet, 1)
	sm.handleTxMsg(&txMsg{tx: btcutil.NewTx(tx), peer: serving})
	require.True(t, pool.HaveTransaction(&hash))
	require.Empty(t, sm.peerStates[waiting].pendingSet)
	require.Empty(t, sm.peerStates[waiting].requestedTxns)
	require.NotContains(t, sm.requestedTxns, hash)
	require.Len(t, sm.requestedTxns, maxRequestedTxns)
}

// TestHeaderRequestCapacityStopsAndReconstructs checks that a denied header
// batch retains only its next item and can reconstruct the remaining heights.
func TestHeaderRequestCapacityStopsAndReconstructs(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, cleanup := makeMockSyncManager(t, &params)
	defer cleanup()
	// One peer fills every slot in this test.
	sm.peerRequestLimit = wire.MaxInvPerMsg
	tip := addCurrentRegtestTip(t, sm, &params)
	owner := newSyncCandidate(t, sm, 1)
	headersPeer := newSyncCandidate(t, sm, 129)
	prev := tip.Hash()
	var blocks []*btcutil.Block
	for h := int32(2); h <= 129; h++ {
		block := buildMaturedBlockWithTx(t, h, prev, tip.MsgBlock().Header.Timestamp.Add(time.Duration(h)*time.Second), &params)
		_, err := sm.chain.ProcessBlockHeader(&block.MsgBlock().Header, blockchain.BFNone, false)
		require.NoError(t, err)
		blocks = append(blocks, block)
		prev = block.Hash()
	}
	for i := uint32(1); i <= maxRequestedBlocks; i++ {
		hash := schedulerHash(i)
		claimed, _ := sm.claimRequest(owner, wire.NewInvVect(wire.InvTypeWitnessBlock, &hash))
		require.True(t, claimed)
	}
	require.Empty(t, sm.buildBlockRequest(headersPeer).InvList)
	state := sm.peerStates[headersPeer]
	require.True(t, state.headerPending, "denied header work must retain its independent job")
	require.Empty(t, state.pendingSet, "header progress must not consume generic pending capacity")
	require.Len(t, sm.requestedBlocks, maxRequestedBlocks)
	sm.handleDonePeerMsg(owner)
	require.Len(t, sm.requestedBlocks, 128)
	for _, block := range blocks {
		require.Same(t, headersPeer, sm.requestedBlocks[*block.Hash()].peer)
	}
	// Delivery and capacity-return handlers service the job. No second builder
	// call or external announcement is needed to obtain the later heights.
	for _, block := range blocks {
		sm.handleBlockMsg(&blockMsg{block: block, peer: headersPeer})
	}
	require.Equal(t, int32(129), sm.chain.BestSnapshot().Height)
	require.Empty(t, sm.requestedBlocks)
}

// TestHeaderJobProgressAtCapacityReturn checks the actual runtime triggers
// without a second direct builder call or another header announcement.
func TestHeaderJobProgressAtCapacityReturn(t *testing.T) {
	for _, trigger := range []string{"completion", "notfound", "expiry", "disconnect"} {
		for _, genericFull := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/generic_full=%v", trigger, genericFull), func(t *testing.T) {
				params := chaincfg.RegressionNetParams
				sm, cleanup := makeMockSyncManager(t, &params)
				defer cleanup()
				// One peer fills every slot in this test.
				sm.peerRequestLimit = wire.MaxInvPerMsg
				tip := addCurrentRegtestTip(t, sm, &params)
				owner := newSyncCandidate(t, sm, 1)
				headersPeer := newSyncCandidate(t, sm, 17)
				prev := tip.Hash()
				var blocks []*btcutil.Block
				for height := int32(2); height <= 17; height++ {
					block := buildMaturedBlockWithTx(t, height, prev, tip.MsgBlock().Header.Timestamp.Add(time.Duration(height)*time.Second), &params)
					_, err := sm.chain.ProcessBlockHeader(&block.MsgBlock().Header, blockchain.BFNone, false)
					require.NoError(t, err)
					blocks = append(blocks, block)
					prev = block.Hash()
				}
				for i := uint32(1); i <= maxRequestedBlocks; i++ {
					hash := schedulerHash(i)
					if i == 1 {
						hash = *blocks[0].Hash()
					}
					claimed, _ := sm.claimRequest(owner, wire.NewInvVect(wire.InvTypeWitnessBlock, &hash))
					require.True(t, claimed)
					if genericFull {
						claimed, _ = sm.claimRequest(owner, wire.NewInvVect(wire.InvTypeWitnessTx, &hash))
						require.True(t, claimed)
						queuedHash := schedulerHash(300000 + i)
						sm.enqueueRequest(headersPeer, wire.NewInvVect(wire.InvTypeWitnessTx, &queuedHash))
					}
				}
				require.Empty(t, sm.buildBlockRequest(headersPeer).InvList)
				require.True(t, sm.peerStates[headersPeer].headerPending)
				if genericFull {
					require.Len(t, sm.peerStates[headersPeer].pendingSet, wire.MaxInvPerMsg)
				}
				switch trigger {
				case "completion":
					sm.handleBlockMsg(&blockMsg{block: blocks[0], peer: owner})
				case "notfound":
					hash := schedulerHash(2)
					response := wire.NewMsgNotFound()
					require.NoError(t, response.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessBlock, &hash)))
					sm.handleNotFoundMsg(&notFoundMsg{notFound: response, peer: owner})
				case "expiry":
					sm.expireRequests(time.Now().Add(maxRequestDuration + time.Second))
				case "disconnect":
					owner.Disconnect()
					sm.handleDonePeerMsg(owner)
				}
				for _, block := range blocks {
					if sm.chain.MainChainHasBlock(block.Hash()) {
						continue
					}
					request, exists := sm.requestedBlocks[*block.Hash()]
					require.True(t, exists, "runtime must request the next indexed block without another builder call")
					sm.handleBlockMsg(&blockMsg{block: block, peer: request.peer})
					require.LessOrEqual(t, len(sm.requestedBlocks), maxRequestedBlocks)
				}
				require.Equal(t, int32(17), sm.chain.BestSnapshot().Height)
				require.False(t, sm.peerStates[headersPeer].headerPending)
			})
		}
	}
}

// TestHeaderJobCursorTracksLineage checks continuation on an extension and
// restart at the actual fork when a higher-work header branch replaces it.
func TestHeaderJobCursorTracksLineage(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, cleanup := makeMockSyncManager(t, &params)
	defer cleanup()
	tip := addCurrentRegtestTip(t, sm, &params)
	p := newSyncCandidate(t, sm, 10)
	prev := tip.Hash()
	for height := int32(2); height <= 9; height++ {
		block := buildMaturedBlockWithTx(t, height, prev, tip.MsgBlock().Header.Timestamp.Add(time.Duration(height)*time.Second), &params)
		_, err := sm.chain.ProcessBlockHeader(&block.MsgBlock().Header, blockchain.BFNone, false)
		require.NoError(t, err)
		prev = block.Hash()
	}
	require.Len(t, sm.buildBlockRequest(p).InvList, 8)
	require.Equal(t, int32(10), sm.peerStates[p].headerCursor)
	extension := buildMaturedBlockWithTx(t, 10, prev, tip.MsgBlock().Header.Timestamp.Add(10*time.Second), &params)
	_, err := sm.chain.ProcessBlockHeader(&extension.MsgBlock().Header, blockchain.BFNone, false)
	require.NoError(t, err)
	require.Len(t, sm.buildBlockRequest(p).InvList, 1)
	require.Equal(t, int32(11), sm.peerStates[p].headerCursor)
	require.Equal(t, *extension.Hash(), sm.peerStates[p].headerPreviousHash)
	prev = tip.Hash()
	var fork []*btcutil.Block
	for height := int32(2); height <= 11; height++ {
		// A distinct timestamp distinguishes this branch while
		// using the production header validator and unchanged regression parameters.
		block := buildMaturedBlockWithTx(t, height, prev, tip.MsgBlock().Header.Timestamp.Add(time.Duration(height+100)*time.Second), &params)
		_, err := sm.chain.ProcessBlockHeader(&block.MsgBlock().Header, blockchain.BFNone, false)
		require.NoError(t, err)
		fork = append(fork, block)
		prev = block.Hash()
	}
	request := sm.buildBlockRequest(p)
	require.Len(t, request.InvList, 10)
	require.Equal(t, *fork[0].Hash(), request.InvList[0].Hash)
	require.Equal(t, *fork[9].Hash(), request.InvList[9].Hash)
	require.Equal(t, int32(12), sm.peerStates[p].headerCursor)
}
