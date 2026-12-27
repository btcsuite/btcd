package netsync

import (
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
