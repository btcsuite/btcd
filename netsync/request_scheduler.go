package netsync

import (
	"time"

	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
)

// requestKind normalizes witness and stripped inventory to one resource kind.
func requestKind(iv *wire.InvVect) int {
	if iv.Type == wire.InvTypeBlock || iv.Type == wire.InvTypeWitnessBlock {
		return 0
	}
	return 1
}

// hasRoom reports whether a peer may be asked for another item of a kind. A
// peer that reached its limit waits until a fifth of it is free. Otherwise
// each arrival would send a getdata of one item, and a peer that is busy
// sending does not read them, so they pile up until the send limit
// disconnects it.
func (sm *SyncManager) hasRoom(state *peerSyncState, kind, inFlight int) bool {
	switch {
	case inFlight >= sm.peerRequestLimit:
		state.full[kind] = true

	case inFlight <= sm.peerRequestLimit-sm.peerRequestLimit/5:
		state.full[kind] = false
	}

	return !state.full[kind]
}

// claimRequest returns whether a request was newly admitted or already owned.
// Both header and inventory admission use the same resource bounds.
func (sm *SyncManager) claimRequest(p *peerpkg.Peer, iv *wire.InvVect) (bool, bool) {
	state := sm.peerStates[p]
	global, local, limit := sm.requestedBlocks, state.requestedBlocks, maxRequestedBlocks
	if requestKind(iv) == 1 {
		global, local, limit = sm.requestedTxns, state.requestedTxns, maxRequestedTxns
	}
	if request, exists := global[iv.Hash]; exists {
		if request.peer != p && !sm.peerAvailable(request.backup) {
			request.backup = p
			request.backupType = iv.Type
			global[iv.Hash] = request
		}
		return false, true
	}
	if len(global) >= limit || !sm.hasRoom(state, requestKind(iv), len(local)) {
		return false, false
	}
	global[iv.Hash] = inFlightRequest{peer: p, requestedAt: time.Now()}
	local[iv.Hash] = struct{}{}
	sm.hasRoom(state, requestKind(iv), len(local))

	return true, true
}

// enqueueRequest keeps finite, deduplicated work until request capacity returns.
// A full peer queue drops the newest announcement without affecting other peers.
func (sm *SyncManager) enqueueRequest(p *peerpkg.Peer, iv *wire.InvVect) {
	state := sm.peerStates[p]
	if state == nil {
		return
	}
	kind := requestKind(iv)
	key := wire.InvVect{Type: wire.InvType(kind), Hash: iv.Hash}
	if state.pendingSet == nil {
		state.pendingSet = make(map[wire.InvVect]struct{})
	}
	if _, ok := state.pendingSet[key]; ok || len(state.pendingSet) >= wire.MaxInvPerMsg {
		return
	}
	copyIV := *iv
	state.pending[kind] = append(state.pending[kind], &copyIV)
	state.pendingSet[key] = struct{}{}
	sm.schedulePeerRequests(p)
}

// schedulePeerRequests coalesces inventory and header work into one peer turn.
func (sm *SyncManager) schedulePeerRequests(p *peerpkg.Peer) {
	state := sm.peerStates[p]
	if !state.requestScheduled {
		state.requestScheduled = true
		sm.requestPeers = append(sm.requestPeers, p)
	}
}

// drainRequests rotates eligible peers after each claim and batches their sends.
// It runs on blockHandler, which owns all request and pending inventory state.
func (sm *SyncManager) drainRequests() {
	messages := make(map[*peerpkg.Peer]*wire.MsgGetData)
	var sendOrder []*peerpkg.Peer
	idle := 0
	for len(sm.requestPeers) > 0 && idle < len(sm.requestPeers) {
		p := sm.requestPeers[0]
		sm.requestPeers[0] = nil
		sm.requestPeers = sm.requestPeers[1:]
		state := sm.peerStates[p]
		if state == nil || !sm.peerAvailable(p) {
			continue
		}
		progressed := false
		for turn := 0; turn < 3; turn++ {
			kind := (state.requestKindCursor + turn) % 3
			if kind == 2 {
				if !state.headerPending || len(sm.requestedBlocks) >= maxRequestedBlocks || !sm.hasRoom(state, 0, len(state.requestedBlocks)) {
					continue
				}
				iv, advanced := sm.nextHeaderRequest(p)
				if iv == nil {
					progressed = advanced || !state.headerPending
					if progressed {
						state.requestKindCursor = 0
						break
					}
					continue
				}
				claimed, _ := sm.claimRequest(p, iv)
				if !claimed {
					continue
				}
				sm.advanceHeaderRequest(state, iv)
				if p.IsWitnessEnabled() {
					iv.Type = wire.InvTypeWitnessBlock
				}
				sm.appendScheduledMessage(messages, &sendOrder, p, iv)
				progressed = true
				state.requestKindCursor = 0
				break
			}
			queue := state.pending[kind]
			if len(queue) == 0 {
				continue
			}
			iv := queue[0]
			known, err := sm.haveInventory(iv)
			if err != nil {
				log.Warnf("Unable to check deferred inventory from %s: %v", p, err)
			}
			claimed, consumed := false, known || err != nil
			if !consumed {
				claimed, consumed = sm.claimRequest(p, iv)
			}
			if !consumed {
				continue
			}
			queue[0] = nil
			state.pending[kind] = queue[1:]
			delete(state.pendingSet, wire.InvVect{Type: wire.InvType(kind), Hash: iv.Hash})
			progressed = true
			if claimed {
				if p.IsWitnessEnabled() {
					if kind == 0 {
						iv.Type = wire.InvTypeWitnessBlock
					} else {
						iv.Type = wire.InvTypeWitnessTx
					}
				}
				sm.appendScheduledMessage(messages, &sendOrder, p, iv)
			}
			state.requestKindCursor = (kind + 1) % 3
			break
		}
		if len(state.pendingSet) > 0 || state.headerPending {
			sm.requestPeers = append(sm.requestPeers, p)
		} else {
			state.requestScheduled = false
		}
		if progressed {
			idle = 0
		} else {
			idle++
		}
	}
	for _, p := range sendOrder {
		p.QueueMessage(messages[p], nil)
	}
}

// appendScheduledMessage keeps each getdata batch within the wire limit.
func (sm *SyncManager) appendScheduledMessage(messages map[*peerpkg.Peer]*wire.MsgGetData, order *[]*peerpkg.Peer, p *peerpkg.Peer, iv *wire.InvVect) {
	if messages[p] == nil {
		messages[p] = wire.NewMsgGetData()
		*order = append(*order, p)
	}
	if len(messages[p].InvList) == wire.MaxInvPerMsg {
		p.QueueMessage(messages[p], nil)
		messages[p] = wire.NewMsgGetData()
	}
	_ = messages[p].AddInvVect(iv)
}
