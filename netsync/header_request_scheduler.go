package netsync

import (
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
)

// nextHeaderRequest reconstructs one unknown header item using bounded work.
// The preceding hash detects actual lineage changes without resetting the
// cursor every time another header extends the same branch.
func (sm *SyncManager) nextHeaderRequest(p *peerpkg.Peer) (*wire.InvVect, bool) {
	state := sm.peerStates[p]
	_, end := sm.chain.BestHeader()
	checkpoint := sm.findNextHeaderCheckpoint(sm.chain.BestSnapshot().Height)
	if checkpoint != nil {
		hash, err := sm.chain.HeaderHashByHeight(checkpoint.Height)
		if err != nil || !hash.IsEqual(checkpoint.Hash) {
			state.headerPending = false
			return nil, false
		}
		end = min(end, checkpoint.Height)
	}
	fork := sm.chain.BestChainHeaderForkHeight()
	if state.headerCursor > fork+1 {
		previous, err := sm.chain.HeaderHashByHeight(state.headerCursor - 1)
		if err != nil || *previous != state.headerPreviousHash {
			state.headerCursor = 0
		}
	}
	if state.headerCursor < fork+1 {
		state.headerCursor = fork + 1
	}
	advanced := false
	for scanned := 0; scanned < wire.MaxInvPerMsg && state.headerCursor <= end; scanned++ {
		hash, err := sm.chain.HeaderHashByHeight(state.headerCursor)
		if err != nil {
			log.Warnf("Unable to reconstruct header request: %v", err)
			return nil, advanced
		}
		iv := wire.NewInvVect(wire.InvTypeBlock, hash)
		known, err := sm.haveInventory(iv)
		if err != nil {
			log.Warnf("Unable to check header inventory: %v", err)
			return nil, advanced
		}
		_, requested := sm.requestedBlocks[*hash]
		if !known && !requested {
			return iv, advanced
		}
		sm.advanceHeaderRequest(state, iv)
		advanced = true
	}
	if state.headerCursor > end {
		state.headerPending = false
	}
	return nil, advanced
}

// advanceHeaderRequest records the branch position after a consumed header.
func (sm *SyncManager) advanceHeaderRequest(state *peerSyncState, iv *wire.InvVect) {
	state.headerPreviousHash = iv.Hash
	state.headerCursor++
}

// rewindHeaderRequests is called when a block that a peer was asked for is
// given up. The header download passes over blocks in flight, so without this a
// block that another peer held would not be asked for again. The scan of every
// other peer starts over, and the sync peer is scheduled to take the block.
//
// The sync peer is not scheduled for a block that it failed to deliver itself,
// as it would be asked again at once. If it takes over the block that the chain
// needs next, its stall timer starts over, as the wait so far was not its fault.
func (sm *SyncManager) rewindHeaderRequests(owner *peerpkg.Peer,
	hash chainhash.Hash) {

	for peer, state := range sm.peerStates {
		if peer != owner {
			state.headerCursor = 0
		}
	}

	if !sm.ibdMode || sm.syncPeer == nil || sm.syncPeer == owner {
		return
	}
	state := sm.peerStates[sm.syncPeer]
	if state != nil && !state.invDrivenSync {
		fork := sm.chain.BestChainHeaderForkHeight()
		next, err := sm.chain.HeaderHashByHeight(fork + 1)
		if err == nil && *next == hash {
			sm.lastProgressTime = time.Now()
		}
		state.headerPending = true
		sm.schedulePeerRequests(sm.syncPeer)
	}
}
