// Copyright (c) 2013-2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mempool"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// minInFlightBlocks is the minimum number of blocks that should be
	// in the request queue for the initial block download mode before
	// requesting more.
	minInFlightBlocks = 10

	// maxRejectedTxns is the maximum number of rejected transactions
	// hashes to store in memory.
	maxRejectedTxns = 1000

	// maxRequestedBlocks is the maximum number of requested block
	// hashes to store in memory.
	maxRequestedBlocks = wire.MaxInvPerMsg

	// maxRequestedTxns is the maximum number of requested transactions
	// hashes to store in memory.
	maxRequestedTxns = wire.MaxInvPerMsg

	// maxStallDuration is the time after which we will disconnect our
	// current sync peer if we haven't made progress.
	maxStallDuration = 3 * time.Minute

	// maxRequestDuration bounds the wait for a request or the next
	// block in an active initial download.
	maxRequestDuration = 3 * time.Minute

	// stallSampleInterval the interval at which we will check to see if our
	// sync has stalled.
	stallSampleInterval = 30 * time.Second
)

// maxResurrectDepth is how many blocks of a rewind, counted from the old tip,
// have their transactions put back into the mempool.  Doing that for thousands
// of blocks takes most of the time of a rewind and leaves millions of
// transactions in the pool.  Bitcoin Core's invalidateblock uses the same
// limit.
const maxResurrectDepth = 10

// zeroHash is the zero value hash (all zeros).  It is defined as a convenience.
var zeroHash chainhash.Hash

// newPeerMsg signifies a newly connected peer to the block handler.
type newPeerMsg struct {
	peer *peerpkg.Peer
}

// blockMsg packages a bitcoin block message and the peer it came from together
// so the block handler has access to that information.
type blockMsg struct {
	block *btcutil.Block
	peer  *peerpkg.Peer
	reply chan struct{}
}

// invMsg packages a bitcoin inv message and the peer it came from together
// so the block handler has access to that information.
type invMsg struct {
	inv  *wire.MsgInv
	peer *peerpkg.Peer
}

// headersMsg packages a bitcoin headers message and the peer it came from
// together so the block handler has access to that information.
type headersMsg struct {
	headers *wire.MsgHeaders
	peer    *peerpkg.Peer
}

// notFoundMsg packages a bitcoin notfound message and the peer it came from
// together so the block handler has access to that information.
type notFoundMsg struct {
	notFound *wire.MsgNotFound
	peer     *peerpkg.Peer
}

// donePeerMsg signifies a newly disconnected peer to the block handler.
type donePeerMsg struct {
	peer *peerpkg.Peer
}

// txMsg packages a bitcoin tx message and the peer it came from together
// so the block handler has access to that information.
type txMsg struct {
	tx    *btcutil.Tx
	peer  *peerpkg.Peer
	reply chan struct{}
}

// getSyncPeerMsg is a message type to be sent across the message channel for
// retrieving the current sync peer.
type getSyncPeerMsg struct {
	reply chan int32
}

// processBlockResponse is a response sent to the reply channel of a
// processBlockMsg.
type processBlockResponse struct {
	isOrphan bool
	err      error
}

// processBlockMsg is a message type to be sent across the message channel
// for requested a block is processed.  Note this call differs from blockMsg
// above in that blockMsg is intended for blocks that came from peers and have
// extra handling whereas this message essentially is just a concurrent safe
// way to call ProcessBlock on the internal block chain instance.
type processBlockMsg struct {
	block *btcutil.Block
	flags blockchain.BehaviorFlags
	reply chan processBlockResponse
}

// isCurrentMsg is a message type to be sent across the message channel for
// requesting whether or not the sync manager believes it is synced with the
// currently connected peers.
type isCurrentMsg struct {
	reply chan bool
}

// pauseMsg is a message type to be sent across the message channel for
// pausing the sync manager.  This effectively provides the caller with
// exclusive access over the manager until a receive is performed on the
// unpause channel.
type pauseMsg struct {
	unpause <-chan struct{}
}

// headerNode is used as a node in a list of headers that are linked together
// between checkpoints.
type headerNode struct {
	height int32
	hash   *chainhash.Hash
}

// peerSyncState stores additional information that the SyncManager tracks
// about a peer.
type peerSyncState struct {
	syncCandidate   bool
	invDrivenSync   bool
	lastInvBlock    *chainhash.Hash
	lastInvFull     bool
	lastBlockAt     time.Time
	requestQueue    []*wire.InvVect
	requestedTxns   map[chainhash.Hash]struct{}
	requestedBlocks map[chainhash.Hash]struct{}
}

// inFlightRequest records who owns a request and a peer that can retry it.
type inFlightRequest struct {
	peer        *peerpkg.Peer
	requestedAt time.Time
	backup      *peerpkg.Peer
	backupType  wire.InvType
}

// limitAdd is a helper function for maps that require a maximum limit by
// evicting a random value if adding the new value would cause it to
// overflow the maximum allowed.
func limitAdd(m map[chainhash.Hash]struct{}, hash chainhash.Hash, limit int) {
	if len(m)+1 > limit {
		// Remove a random entry from the map.  For most compilers, Go's
		// range statement iterates starting at a random item although
		// that is not 100% guaranteed by the spec.  The iteration order
		// is not important here because an adversary would have to be
		// able to pull off preimage attacks on the hashing function in
		// order to target eviction of specific entries anyways.
		for txHash := range m {
			delete(m, txHash)
			break
		}
	}
	m[hash] = struct{}{}
}

// SyncManager is used to communicate block related messages with peers. The
// SyncManager is started as by executing Start() in a goroutine. Once started,
// it selects peers to sync from and starts the initial block download. Once the
// chain is in sync, the SyncManager handles incoming block and header
// notifications and relays announcements of new blocks to peers.
type SyncManager struct {
	peerNotifier   PeerNotifier
	started        int32
	shutdown       int32
	chain          *blockchain.BlockChain
	txMemPool      *mempool.TxPool
	chainParams    *chaincfg.Params
	progressLogger *blockProgressLogger
	msgChan        chan interface{}
	wg             sync.WaitGroup
	quit           chan struct{}

	// These fields should only be accessed from the blockHandler thread
	rejectedTxns     map[chainhash.Hash]struct{}
	requestedTxns    map[chainhash.Hash]inFlightRequest
	requestedBlocks  map[chainhash.Hash]inFlightRequest
	syncPeer         *peerpkg.Peer
	headerSource     *peerpkg.Peer
	peerStates       map[*peerpkg.Peer]*peerSyncState
	lastProgressTime time.Time

	// The following fields are used for the initial block download mode.
	ibdMode bool

	// An optional fee estimator.
	feeEstimator *mempool.FeeEstimator

	// rewindTop is the height of the first block that was disconnected
	// since the last one that was connected, or zero.
	rewindTop atomic.Int32
}

// findNextHeaderCheckpoint returns the next checkpoint after the passed height.
// It returns nil when there is not one either because the height is already
// later than the final checkpoint or some other reason such as disabled
// checkpoints.
func (sm *SyncManager) findNextHeaderCheckpoint(height int32) *chaincfg.Checkpoint {
	checkpoints := sm.chain.Checkpoints()
	if len(checkpoints) == 0 {
		return nil
	}

	// There is no next checkpoint if the height is already after the final
	// checkpoint.
	finalCheckpoint := &checkpoints[len(checkpoints)-1]
	if height >= finalCheckpoint.Height {
		return nil
	}

	// Find the next checkpoint.
	nextCheckpoint := finalCheckpoint
	for i := len(checkpoints) - 2; i >= 0; i-- {
		if height >= checkpoints[i].Height {
			break
		}
		nextCheckpoint = &checkpoints[i]
	}
	return nextCheckpoint
}

// fetchHigherPeers returns all the peers that are at a higher block than the
// given height.  The peers that are not sync candidates are omitted from the
// returned list.
func (sm *SyncManager) fetchHigherPeers(height int32) []*peerpkg.Peer {
	higherPeers := make([]*peerpkg.Peer, 0, len(sm.peerStates))
	for peer, state := range sm.peerStates {
		if !sm.peerAvailable(peer) || !state.syncCandidate {
			continue
		}

		if peer.LastBlock() <= height {
			continue
		}

		higherPeers = append(higherPeers, peer)
	}

	return higherPeers
}

// peerAvailable reports whether a peer remains registered and has not started
// disconnecting. A done event can arrive after the peer's Done channel closes.
func (sm *SyncManager) peerAvailable(peer *peerpkg.Peer) bool {
	if peer == nil || sm.peerStates[peer] == nil {
		return false
	}
	select {
	case <-peer.Done():
		return false
	default:
		return true
	}
}

// isInIBDMode returns true if there's more blocks needed to be downloaded to
// catch up to the latest chain tip.
func (sm *SyncManager) isInIBDMode() bool {
	best := sm.chain.BestSnapshot()
	higherPeers := sm.fetchHigherPeers(best.Height)
	if sm.chain.IsCurrent() && len(higherPeers) == 0 {
		return false
	}

	return true
}

// fetchHeaders randomly picks a peer that has a higher advertised header
// and pushes a get headers message to it.
func (sm *SyncManager) fetchHeaders() {
	_, height := sm.chain.BestHeader()
	higherPeers := sm.fetchHigherPeers(height)
	if len(higherPeers) == 0 {
		log.Warnf("No sync peer candidates available")
		return
	}
	bestPeer := higherPeers[rand.Intn(len(higherPeers))]

	locator, err := sm.chain.LatestBlockLocatorByHeader()
	if err != nil {
		log.Errorf("Failed to get block locator for the "+
			"latest block header: %v", err)
		return
	}

	log.Infof("Downloading headers for blocks %d to "+
		"%d from peer %s", height+1,
		bestPeer.LastBlock(), bestPeer.Addr())

	bestPeer.PushGetHeadersMsg(locator, &zeroHash)

	sm.ibdMode = true
	sm.syncPeer = bestPeer
}

// startSync will choose the best peer among the available candidate peers to
// download/sync the blockchain from.  When syncing is already running, it
// simply returns.  It also examines the candidates for any which are no longer
// candidates and removes them as needed.
func (sm *SyncManager) startSync() {
	// Return now if we're already syncing.
	if sm.syncPeer != nil {
		return
	}

	// Check to see if we're in the initial block download mode.
	if !sm.isInIBDMode() {
		return
	}

	// If we're in the initial block download mode, check if we have
	// peers that we can download headers from.
	_, bestHeaderHeight := sm.chain.BestHeader()
	higherHeaderPeers := sm.fetchHigherPeers(bestHeaderHeight)
	if len(higherHeaderPeers) != 0 {
		sm.fetchHeaders()

		// Reset the last progress time now that we have a
		// non-nil syncPeer to avoid the stall handler firing
		// before any headers have been received.
		if sm.syncPeer != nil {
			sm.lastProgressTime = time.Now()
		}
		return
	}

	// We don't have any more headers to download at this
	// point so start asking for blocks.
	best := sm.chain.BestSnapshot()
	higherPeers := sm.fetchHigherPeers(best.Height)

	// Pick randomly from the set of peers greater than our
	// block height, falling back to a random peer of the same
	// height if none are greater.
	//
	// TODO(conner): Use a better algorithm to ranking peers based on
	// observed metrics and/or sync in parallel.
	var bestPeer *peerpkg.Peer
	switch {
	case len(higherPeers) > 0:
		bestPeer = higherPeers[rand.Intn(len(higherPeers))]
	}

	if bestPeer == nil {
		log.Warnf("No sync peer candidates available")
		return
	}

	sm.syncPeer = bestPeer
	sm.ibdMode = true
	state := sm.peerStates[bestPeer]
	state.invDrivenSync = false
	state.lastInvBlock = nil
	state.lastInvFull = false

	// Reset the last progress time now that we have a non-nil
	// syncPeer to avoid instantly detecting it as stalled in the
	// event the progress time hasn't been updated recently.
	sm.lastProgressTime = time.Now()

	log.Infof("Syncing to block height %d from peer %v",
		sm.syncPeer.LastBlock(), sm.syncPeer.Addr())
	// The best header branch belongs to another peer or survived a restart.
	// Ask this peer for inventory from the validated tip instead of asking
	// it for blocks it never announced. Checkpointed sync still requires
	// proof from the checkpoint header.
	if sm.findNextHeaderCheckpoint(best.Height) == nil &&
		sm.headerSource != bestPeer {

		sm.startInvDrivenSync(bestPeer)
		return
	}
	sm.fetchHeaderBlocks(sm.syncPeer)
}

// startInvDrivenSync requests the selected peer's own branch from the
// validated tip after the last checkpoint.
func (sm *SyncManager) startInvDrivenSync(peer *peerpkg.Peer) {
	state := sm.peerStates[peer]
	if state == nil || state.invDrivenSync {
		return
	}
	locator, err := sm.chain.LatestBlockLocator()
	if err != nil {
		log.Errorf("Failed to get block locator for the latest block: %v", err)
		return
	}
	state.invDrivenSync = true
	state.lastInvBlock = nil
	state.lastInvFull = false
	peer.PushGetBlocksMsg(locator, &zeroHash)
}

// isSyncCandidate returns whether or not the peer is a candidate to consider
// syncing from.
func (sm *SyncManager) isSyncCandidate(peer *peerpkg.Peer) bool {
	var (
		nodeServices = peer.Services()
		fullNode     = nodeServices.HasFlag(wire.SFNodeNetwork)
		prunedNode   = nodeServices.HasFlag(wire.SFNodeNetworkLimited)
	)

	// We check the node's ability to serve blocks first.
	switch {
	case fullNode:
		// Node is a sync candidate if it has all the blocks.

	case prunedNode:
		// Even if the peer is pruned, if they have the node network
		// limited flag, they are able to serve 2 days worth of blocks
		// from the current tip. Therefore, check if our chaintip is
		// within that range.
		bestHeight := sm.chain.BestSnapshot().Height
		peerLastBlock := peer.LastBlock()

		// bestHeight+1 as we need the peer to serve us the next block,
		// not the one we already have.
		if bestHeight+1 <=
			peerLastBlock-wire.NodeNetworkLimitedBlockThreshold {

			return false
		}

	default:
		// If the peer isn't an archival node, and it's not signaling
		// NODE_NETWORK_LIMITED, we can't sync off of this node.
		return false
	}

	// We can skip the deployment requirement for local test networks.
	switch sm.chainParams.Name {
	case chaincfg.RegressionNetParams.Name, chaincfg.SimNetParams.Name:
		// Being able to serve blocks in the range we need is the only
		// requirement for regtest and simnet. Any light clients such as
		// Neutrino would fail above already.
		return true
	}

	// If the segwit soft-fork package has activated, then the peer must
	// also be upgraded.
	segwitActive, err := sm.chain.IsDeploymentActive(
		chaincfg.DeploymentSegwit,
	)
	if err != nil {
		log.Errorf("Unable to query for segwit soft-fork state: %v",
			err)
	}

	if segwitActive && !peer.IsWitnessEnabled() {
		return false
	}

	// Candidate if all checks passed.
	return true
}

// handleNewPeerMsg deals with new peers that have signalled they may
// be considered as a sync peer (they have already successfully negotiated).  It
// also starts syncing if needed.  It is invoked from the syncHandler goroutine.
func (sm *SyncManager) handleNewPeerMsg(peer *peerpkg.Peer) {
	// Ignore if in the process of shutting down.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}

	log.Infof("New valid peer %s (%s)", peer, peer.UserAgent())

	// Initialize the peer state.
	isSyncCandidate := sm.isSyncCandidate(peer)
	sm.peerStates[peer] = &peerSyncState{
		syncCandidate:   isSyncCandidate,
		requestedTxns:   make(map[chainhash.Hash]struct{}),
		requestedBlocks: make(map[chainhash.Hash]struct{}),
	}

	// Start syncing by choosing the best candidate if needed.
	if isSyncCandidate && sm.syncPeer == nil {
		sm.startSync()
	}
}

// handleStallSample will switch to a new sync peer if the current one has
// stalled. This is detected when by comparing the last progress timestamp with
// the current time, and disconnecting the peer if we stalled before reaching
// their highest advertised block.
func (sm *SyncManager) handleStallSample() {
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}
	sm.expireRequests(time.Now())

	// If we don't have an active sync peer, exit early.
	if sm.syncPeer == nil {
		return
	}

	// If the stall timeout has not elapsed, exit early.
	if time.Since(sm.lastProgressTime) <= maxStallDuration {
		return
	}

	// Check to see that the peer's sync state exists.
	state, exists := sm.peerStates[sm.syncPeer]
	if !exists {
		return
	}

	retries := make(map[*peerpkg.Peer][]*wire.InvVect)
	sm.clearRequestedState(sm.syncPeer, state, retries)

	disconnectSyncPeer := sm.shouldDCStalledSyncPeer()
	sm.updateSyncPeer(disconnectSyncPeer)
	sm.retryRequests(retries)
}

// expireRequests releases requests that have outlived their owner. A second
// announcement can be retried without waiting for the peer to announce it again.
func (sm *SyncManager) expireRequests(now time.Time) {
	retries := make(map[*peerpkg.Peer][]*wire.InvVect)
	for hash, request := range sm.requestedBlocks {
		if now.Sub(request.requestedAt) <= maxRequestDuration {
			continue
		}

		// A batch can take longer than the request timeout. Only block
		// delivery extends the deadline for the rest of the batch.
		state := sm.peerStates[request.peer]
		if sm.ibdMode && request.peer == sm.syncPeer && state != nil &&
			now.Sub(state.lastBlockAt) <= maxRequestDuration {

			continue
		}

		delete(sm.requestedBlocks, hash)
		if state != nil {
			delete(state.requestedBlocks, hash)
		}
		if request.peer == sm.syncPeer {
			request.peer.Disconnect()
		}
		addRequestRetry(retries, hash, request)
	}
	for hash, request := range sm.requestedTxns {
		if now.Sub(request.requestedAt) <= maxRequestDuration {
			continue
		}

		delete(sm.requestedTxns, hash)
		if state := sm.peerStates[request.peer]; state != nil {
			delete(state.requestedTxns, hash)
		}
		addRequestRetry(retries, hash, request)
	}
	sm.retryRequests(retries)
}

// addRequestRetry records the first alternate announcer for a released request.
func addRequestRetry(retries map[*peerpkg.Peer][]*wire.InvVect,
	hash chainhash.Hash, request inFlightRequest) {

	if request.backup == nil {
		return
	}
	retries[request.backup] = append(retries[request.backup],
		wire.NewInvVect(request.backupType, &hash))
}

// retryRequests asks live alternate announcers for released inventory.
func (sm *SyncManager) retryRequests(retries map[*peerpkg.Peer][]*wire.InvVect) {
	for peer, invVects := range retries {
		if !sm.peerAvailable(peer) {
			continue
		}
		for len(invVects) > 0 {
			inv := wire.NewMsgInv()
			for len(invVects) > 0 && len(inv.InvList) < wire.MaxInvPerMsg {
				_ = inv.AddInvVect(invVects[0])
				invVects = invVects[1:]
			}
			sm.handleInvMsg(&invMsg{inv: inv, peer: peer})
		}
	}
}

// shouldDCStalledSyncPeer determines whether or not we should disconnect a
// stalled sync peer. If the peer has stalled and its reported height is greater
// than our own best height, we will disconnect it. Otherwise, we will keep the
// peer connected in case we are already at tip.
func (sm *SyncManager) shouldDCStalledSyncPeer() bool {
	lastBlock := sm.syncPeer.LastBlock()
	startHeight := sm.syncPeer.StartingHeight()

	var peerHeight int32
	if lastBlock > startHeight {
		peerHeight = lastBlock
	} else {
		peerHeight = startHeight
	}

	// If we've stalled out yet the sync peer reports having more blocks for
	// us we will disconnect them. This allows us at tip to not disconnect
	// peers when we are equal or they temporarily lag behind us.
	best := sm.chain.BestSnapshot()
	return peerHeight > best.Height
}

// handleDonePeerMsg deals with peers that have signalled they are done.  It
// removes the peer as a candidate for syncing and in the case where it was
// the current sync peer, attempts to select a new best peer to sync from.  It
// is invoked from the syncHandler goroutine.
func (sm *SyncManager) handleDonePeerMsg(peer *peerpkg.Peer) {
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received done peer message for unknown peer %s", peer)
		return
	}

	// Remove the peer from the list of candidate peers.
	delete(sm.peerStates, peer)

	log.Infof("Lost peer %s", peer)

	retries := make(map[*peerpkg.Peer][]*wire.InvVect)
	sm.clearRequestedState(peer, state, retries)

	if peer == sm.syncPeer {
		// Update the sync peer. The server has already disconnected the
		// peer before signaling to the sync manager.
		sm.updateSyncPeer(false)
	}
	sm.retryRequests(retries)
}

// clearRequestedState releases a peer's requests while preserving requests
// that another peer already owns.
func (sm *SyncManager) clearRequestedState(peer *peerpkg.Peer,
	state *peerSyncState, retries map[*peerpkg.Peer][]*wire.InvVect) {

	for txHash := range state.requestedTxns {
		delete(state.requestedTxns, txHash)
		request, exists := sm.requestedTxns[txHash]
		if exists && request.peer == peer {
			delete(sm.requestedTxns, txHash)
			addRequestRetry(retries, txHash, request)
		}
	}

	for blockHash := range state.requestedBlocks {
		delete(state.requestedBlocks, blockHash)
		request, exists := sm.requestedBlocks[blockHash]
		if exists && request.peer == peer {
			delete(sm.requestedBlocks, blockHash)
			addRequestRetry(retries, blockHash, request)
		}
	}
}

// updateSyncPeer choose a new sync peer to replace the current one. If
// dcSyncPeer is true, this method will also disconnect the current sync peer.
// If we are in header first mode, any header state related to prefetching is
// also reset in preparation for the next sync peer.
func (sm *SyncManager) updateSyncPeer(dcSyncPeer bool) {
	log.Debugf("Updating sync peer, no progress for: %v",
		time.Since(sm.lastProgressTime))

	// First, disconnect the current sync peer if requested.
	if dcSyncPeer {
		sm.syncPeer.Disconnect()
	}

	sm.syncPeer = nil
	// A direct block can put the best chain ahead of its header view.
	// Clear IBD only if the header tip is on the validated chain.
	_, bestHeaderHeight := sm.chain.BestHeader()
	if sm.chain.IsCurrent() &&
		sm.chain.BestChainHeaderForkHeight() == bestHeaderHeight {

		sm.ibdMode = false
	}
	sm.startSync()
}

// handleTxMsg handles transaction messages from all peers.
func (sm *SyncManager) handleTxMsg(tmsg *txMsg) {
	peer := tmsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received tx message from unknown peer %s", peer)
		return
	}

	// NOTE:  BitcoinJ, and possibly other wallets, don't follow the spec of
	// sending an inventory message and allowing the remote peer to decide
	// whether or not they want to request the transaction via a getdata
	// message.  Unfortunately, the reference implementation permits
	// unrequested data, so it has allowed wallets that don't follow the
	// spec to proliferate.  While this is not ideal, there is no check here
	// to disconnect peers for sending unsolicited transactions to provide
	// interoperability.
	txHash := tmsg.tx.Hash()

	// Ignore transactions that we have already rejected.  Do not
	// send a reject message here because if the transaction was already
	// rejected, the transaction was unsolicited.
	if _, exists = sm.rejectedTxns[*txHash]; exists {
		log.Debugf("Ignoring unsolicited previously rejected "+
			"transaction %v from %s", txHash, peer)
		return
	}

	// Process the transaction to include validation, insertion in the
	// memory pool, orphan handling, etc.
	acceptedTxs, err := sm.txMemPool.ProcessTransaction(tmsg.tx,
		true, true, mempool.Tag(peer.ID()))

	// Remove transaction from request maps. Either the mempool/chain
	// already knows about it and as such we shouldn't have any more
	// instances of trying to fetch it, or we failed to insert and thus
	// we'll retry next time we get an inv.
	delete(state.requestedTxns, *txHash)
	delete(sm.requestedTxns, *txHash)

	if err != nil {
		// Do not request this transaction again until a new block
		// has been processed.
		limitAdd(sm.rejectedTxns, *txHash, maxRejectedTxns)

		// When the error is a rule error, it means the transaction was
		// simply rejected as opposed to something actually going wrong,
		// so log it as such.  Otherwise, something really did go wrong,
		// so log it as an actual error.
		if _, ok := err.(mempool.RuleError); ok {
			log.Debugf("Rejected transaction %v from %s: %v",
				txHash, peer, err)
		} else {
			log.Errorf("Failed to process transaction %v: %v",
				txHash, err)
		}

		// Convert the error into an appropriate reject message and
		// send it.
		code, reason := mempool.ErrToRejectErr(err)
		peer.PushRejectMsg(wire.CmdTx, code, reason, txHash, false)
		return
	}

	sm.peerNotifier.AnnounceNewTransactions(acceptedTxs)
}

// current returns true when the validated chain is recent and the best header
// chain has no unconnected or divergent blocks.
func (sm *SyncManager) current() bool {
	if !sm.chain.IsCurrent() {
		return false
	}

	// A peer's unverified version height cannot make the validated tip
	// non-current. A known header branch can, even after its peer leaves.
	_, headerHeight := sm.chain.BestHeader()
	return sm.chain.BestChainHeaderForkHeight() == headerHeight
}

// checkHeadersList checks if the sync manager is in the initial block download
// mode and returns if the given block hash is a checkpointed block and the
// behavior flags for this block.  If the block is still under the checkpoint,
// then it's given the fast-add flag.
func (sm *SyncManager) checkHeadersList(blockHash *chainhash.Hash) (
	bool, blockchain.BehaviorFlags) {

	// Always return false and BFNone if we're not in ibd mode.
	if !sm.ibdMode {
		return false, blockchain.BFNone
	}

	isCheckpointBlock := false
	behaviorFlags := blockchain.BFNone

	// If we don't already know this is a valid header, return false and
	// BFNone.
	if !sm.chain.IsValidHeader(blockHash) {
		return false, blockchain.BFNone
	}

	height, err := sm.chain.HeaderHeightByHash(*blockHash)
	if err != nil {
		return false, blockchain.BFNone
	}

	// Since findNextHeaderCheckpoint returns the next checkpoint after the
	// passed height, we do a -1 to include the current block.
	checkpoint := sm.findNextHeaderCheckpoint(height - 1)
	if checkpoint == nil {
		return false, blockchain.BFNone
	}

	// Fast-add is safe only after the header chain reaches the checkpoint.
	checkpointHash, err := sm.chain.HeaderHashByHeight(checkpoint.Height)
	if err != nil || !checkpointHash.IsEqual(checkpoint.Hash) {
		return false, blockchain.BFNone
	}
	behaviorFlags |= blockchain.BFFastAdd
	if blockHash.IsEqual(checkpoint.Hash) {
		isCheckpointBlock = true
	}

	return isCheckpointBlock, behaviorFlags
}

// handleBlockMsg handles block messages from all peers.
func (sm *SyncManager) handleBlockMsg(bmsg *blockMsg) {
	peer := bmsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received block message from unknown peer %s", peer)
		return
	}

	// If we didn't ask for this block then the peer is misbehaving.
	blockHash := bmsg.block.Hash()
	if _, exists = state.requestedBlocks[*blockHash]; !exists {
		// The regression test intentionally sends some blocks twice
		// to test duplicate block insertion fails.  Don't disconnect
		// the peer or ignore the block when we're in regression test
		// mode in this case so the chain code is actually fed the
		// duplicate blocks.
		if sm.chainParams.Name != chaincfg.RegressionNetParams.Name {
			log.Warnf("Got unrequested block %v from %s -- "+
				"disconnecting", blockHash, peer.Addr())
			peer.Disconnect()
			return
		}
	}

	// Check if the block is eligible for less validation since the headers
	// have already been verified to link together and are valid up to the
	// next checkpoint.
	isCheckpointBlock, behaviorFlags := sm.checkHeadersList(blockHash)

	// Remove block from request maps. Either chain will know about it and
	// so we shouldn't have any more instances of trying to fetch it, or we
	// will fail the insert and thus we'll retry next time we get an inv.
	delete(state.requestedBlocks, *blockHash)
	delete(sm.requestedBlocks, *blockHash)

	// Process the block to include validation, best chain selection, orphan
	// handling, etc.
	prevHeaderHash, prevHeaderHeight := sm.chain.BestHeader()
	_, isOrphan, err := sm.chain.ProcessBlock(bmsg.block, behaviorFlags)
	if err != nil {
		// When the error is a rule error, it means the block was simply
		// rejected as opposed to something actually going wrong, so log
		// it as such.  Otherwise, something really did go wrong, so log
		// it as an actual error.
		if _, ok := err.(blockchain.RuleError); ok {
			log.Infof("Rejected block %v from %s: %v", blockHash,
				peer, err)
		} else {
			log.Errorf("Failed to process block %v: %v",
				blockHash, err)
		}
		if dbErr, ok := err.(database.Error); ok && dbErr.ErrorCode ==
			database.ErrCorruption {
			panic(dbErr)
		}

		// Convert the error into an appropriate reject message and
		// send it.
		code, reason := mempool.ErrToRejectErr(err)
		peer.PushRejectMsg(wire.CmdBlock, code, reason, blockHash, false)
		return
	}
	headerHash, headerHeight := sm.chain.BestHeader()
	if headerHeight != prevHeaderHeight ||
		!headerHash.IsEqual(&prevHeaderHash) {

		sm.headerSource = peer
	}

	// Meta-data about the new block this peer is reporting. We use this
	// below to update this peer's latest block height and the heights of
	// other peers based on their last announced block hash. This allows us
	// to dynamically update the block heights of peers, avoiding stale
	// heights when looking for a new sync peer. Upon acceptance of a block
	// we also use this information to update the block heights over other
	// peers whose invs may have been ignored while syncing.
	var heightUpdate int32
	var blkHashUpdate *chainhash.Hash

	// Request the parents for the orphan block from the peer that sent it.
	if isOrphan {
		orphanRoot := sm.chain.GetOrphanRoot(blockHash)
		locator, err := sm.chain.LatestBlockLocator()
		if err != nil {
			log.Warnf("Failed to get block locator for the "+
				"latest block: %v", err)
		} else {
			peer.PushGetBlocksMsg(locator, orphanRoot)
		}
	} else {
		if peer == sm.syncPeer {
			sm.lastProgressTime = time.Now()
			state.lastBlockAt = sm.lastProgressTime
		}

		// When the block is not an orphan, log information about it and
		// update the chain state.
		sm.progressLogger.LogBlockHeight(bmsg.block, sm.chain)

		// Update this peer's latest block height, for future
		// potential sync node candidacy.
		best := sm.chain.BestSnapshot()
		heightUpdate = best.Height
		blkHashUpdate = &best.Hash

		// Clear the rejected transactions.
		sm.rejectedTxns = make(map[chainhash.Hash]struct{})
	}

	// Update the block height for this peer. But only send a message to
	// the server for updating peer heights if our chain is "current". An
	// orphan's coinbase height has not been checked against its parent.
	// This avoids sending a spammy amount of messages while syncing.
	if blkHashUpdate != nil && heightUpdate != 0 {
		peer.UpdateLastBlockHeight(heightUpdate)
		if sm.current() {
			go sm.peerNotifier.UpdatePeerHeights(blkHashUpdate, heightUpdate,
				peer)
		}
	}

	// If we are not in the initial block download mode, it's a good time to
	// periodically flush the blockchain cache because we don't expect new
	// blocks immediately.  After that, there is nothing more to do.
	if !sm.ibdMode {
		if err := sm.chain.FlushUtxoCache(blockchain.FlushPeriodic); err != nil {
			log.Errorf("Error while flushing the blockchain cache: %v", err)
		}
		return
	}
	bestHeight := sm.chain.BestSnapshot().Height
	if sm.syncPeer != nil &&
		sm.findNextHeaderCheckpoint(bestHeight) == nil &&
		sm.headerSource != sm.syncPeer && !state.invDrivenSync {

		// Ask for the replacement peer's branch only when it claims more
		// blocks or the best header still diverges from the validated tip.
		// A fully connected tip can finish IBD without another inventory.
		_, bestHeaderHeight := sm.chain.BestHeader()
		if bestHeight < sm.syncPeer.LastBlock() ||
			sm.chain.BestChainHeaderForkHeight() != bestHeaderHeight {

			sm.startInvDrivenSync(sm.syncPeer)
			return
		}
	}
	if state.invDrivenSync {
		best := sm.chain.BestSnapshot()
		if len(state.requestedBlocks) != 0 {
			return
		}
		if state.lastInvBlock != nil &&
			(state.lastInvFull || best.Height < peer.LastBlock()) {

			locator := sm.chain.BlockLocatorFromHash(state.lastInvBlock)
			peer.PushGetBlocksMsg(locator, &zeroHash)
			state.lastInvBlock = nil
			state.lastInvFull = false
			if best.Height >= peer.LastBlock() {
				sm.ibdMode = false
				sm.syncPeer = nil
			}
			return
		}
		if best.Height >= peer.LastBlock() {
			sm.ibdMode = false
			sm.syncPeer = nil
			state.invDrivenSync = false
			state.lastInvBlock = nil
			state.lastInvFull = false
		}
		return
	}

	// If we're on a checkpointed block, check if we still have checkpoints
	// to let the user know if we're switching to normal mode.
	if isCheckpointBlock {
		log.Infof("Continuing IBD, on checkpoint block %v(%v)",
			bmsg.block.Hash(), bmsg.block.Height())
		nextCheckpoint := sm.findNextHeaderCheckpoint(bmsg.block.Height())
		if nextCheckpoint == nil {
			log.Infof("Reached the final checkpoint -- " +
				"switching to normal mode")
		}
	}

	// Fetch more blocks if we're still not caught up to the best header and
	// the number of in-flight blocks has dropped below the minimum threshold.
	_, lastHeight := sm.chain.BestHeader()
	if bmsg.block.Height() < lastHeight &&
		len(state.requestedBlocks) < minInFlightBlocks {
		sm.fetchHeaderBlocks(sm.syncPeer)
		return
	}

	// With no selected peer past the final checkpoint, an equal-height
	// divergent header cannot make progress in IBD: its old source is gone
	// and later inventory would be ignored. Let ordinary inventory heal it.
	unsourcedTip := sm.syncPeer == nil &&
		sm.findNextHeaderCheckpoint(bestHeight) == nil &&
		bestHeight >= lastHeight
	if bmsg.block.Height() >= lastHeight &&
		(sm.chain.BestChainHeaderForkHeight() == lastHeight ||
			unsourcedTip) {
		log.Infof("Finished the initial block download and "+
			"caught up to block %v(%v) -- now listening to blocks.",
			bmsg.block.Hash(), bmsg.block.Height())
		sm.ibdMode = false
	}
}

// fetchHeaderBlocks creates and sends a request to the given peer for the next
// list of blocks to be downloaded based on the current list of headers.
func (sm *SyncManager) fetchHeaderBlocks(peer *peerpkg.Peer) {
	if peer == nil {
		log.Warnf("fetchHeaderBlocks called with a nil peer")
		return
	}

	gdmsg := sm.buildBlockRequest(peer)
	if len(gdmsg.InvList) > 0 {
		// Inventory can restart a checkpointed download after IBD
		// ended at an earlier checkpoint. Resume the block refill
		// loop once the headers prove the next range.
		if !sm.ibdMode && (sm.syncPeer == nil || sm.syncPeer == peer) &&
			sm.findNextHeaderCheckpoint(sm.chain.BestSnapshot().Height) != nil {

			sm.syncPeer = peer
			sm.ibdMode = true
			sm.lastProgressTime = time.Now()
		}
		peer.QueueMessage(gdmsg, nil)
	}
}

// buildBlockRequest builds a getdata message for blocks that need to be
// downloaded based on the current list of headers.
//
// Start fetching from the fork point between the best chain and
// the best header chain rather than from the best chain height.
// When the best header chain has diverged (e.g. due to a reorg),
// blocks between the fork point and the current height on the new
// chain are different and must also be downloaded.
func (sm *SyncManager) buildBlockRequest(peer *peerpkg.Peer) *wire.MsgGetData {
	// Return early if the peer is nil.
	if peer == nil {
		return wire.NewMsgGetDataSizeHint(0)
	}

	_, bestHeaderHeight := sm.chain.BestHeader()
	// Download through a checkpoint only after the best header chain proves
	// it. Do not queue blocks beyond that checkpoint in the same batch.
	checkpoint := sm.findNextHeaderCheckpoint(sm.chain.BestSnapshot().Height)
	if checkpoint != nil {
		hash, err := sm.chain.HeaderHashByHeight(checkpoint.Height)
		if err != nil || !hash.IsEqual(checkpoint.Hash) {
			return wire.NewMsgGetDataSizeHint(0)
		}
		bestHeaderHeight = min(bestHeaderHeight, checkpoint.Height)
	}

	forkHeight := sm.chain.BestChainHeaderForkHeight()
	if bestHeaderHeight < forkHeight {
		// Should never happen but we're guarding against the uint cast
		// that happens below.
		return wire.NewMsgGetDataSizeHint(0)
	}
	length := bestHeaderHeight - forkHeight
	gdmsg := wire.NewMsgGetDataSizeHint(uint(length))
	numRequested := 0
	for h := forkHeight + 1; h <= bestHeaderHeight; h++ {
		hash, err := sm.chain.HeaderHashByHeight(h)
		if err != nil {
			log.Warnf("error while fetching the block hash for height %v -- %v",
				h, err)
			return gdmsg
		}

		iv := wire.NewInvVect(wire.InvTypeBlock, hash)
		haveInv, err := sm.haveInventory(iv)
		if err != nil {
			log.Warnf("Unexpected failure when checking for "+
				"existing inventory during header block "+
				"fetch: %v", err)
		}
		if !haveInv {
			// Skip blocks that are already in-flight to avoid
			// sending duplicate getdata requests. Duplicates
			// cause the peer to send the block twice; the second
			// copy arrives after the first has been processed and
			// removed from requestedBlocks, triggering an
			// "unrequested block" disconnect.
			if _, exists := sm.requestedBlocks[*hash]; exists {
				continue
			}

			peerState := sm.peerStates[peer]

			sm.requestedBlocks[*hash] = inFlightRequest{
				peer: peer, requestedAt: time.Now(),
			}
			peerState.requestedBlocks[*hash] = struct{}{}

			// If we're fetching from a witness enabled peer
			// post-fork, then ensure that we receive all the
			// witness data in the blocks.
			if peer.IsWitnessEnabled() {
				iv.Type = wire.InvTypeWitnessBlock
			}

			gdmsg.AddInvVect(iv)
			numRequested++
		}

		if numRequested >= wire.MaxInvPerMsg {
			break
		}
	}
	return gdmsg
}

// handleHeadersMsg handles block header messages from all peers. Headers are
// requested when performing IBD and after inventory before a checkpoint.
func (sm *SyncManager) handleHeadersMsg(hmsg *headersMsg) {
	peer := hmsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received headers message from unknown peer %s", peer)
		return
	}
	if sm.ibdMode && peer != sm.syncPeer {
		return
	}
	if sm.ibdMode && state.invDrivenSync {
		return
	}

	// Nothing to do for an empty headers message.
	msg := hmsg.headers
	numHeaders := len(msg.Headers)
	if numHeaders == 0 {
		if sm.ibdMode && sm.headerSource != peer &&
			sm.findNextHeaderCheckpoint(
				sm.chain.BestSnapshot().Height) == nil {

			sm.startInvDrivenSync(peer)
		}
		return
	}

	prevBestHash, prevBestHeight := sm.chain.BestHeader()
	for _, blockHeader := range msg.Headers {
		_, err := sm.chain.ProcessBlockHeader(
			blockHeader, blockchain.BFNone, false,
		)
		if err != nil {
			bestHash, bestHeight := sm.chain.BestHeader()
			if bestHeight != prevBestHeight ||
				!bestHash.IsEqual(&prevBestHash) {

				sm.headerSource = peer
			}
			log.Warnf("Received block header from peer %v "+
				"failed header verification -- disconnecting",
				peer.Addr())
			peer.Disconnect()
			return
		}

		sm.progressLogger.SetLastLogTime(time.Now())
	}

	bestHash, bestHeight := sm.chain.BestHeader()
	bestAdvanced := bestHeight != prevBestHeight ||
		!bestHash.IsEqual(&prevBestHash)
	if bestAdvanced {
		sm.headerSource = peer
	}
	if sm.ibdMode {
		if !bestAdvanced && sm.headerSource != peer &&
			sm.findNextHeaderCheckpoint(
				sm.chain.BestSnapshot().Height) == nil {

			sm.startInvDrivenSync(peer)
			return
		}

		// Update the last progress time to prevent the stall handler
		// from disconnecting the sync peer during header download.
		if bestAdvanced {
			sm.lastProgressTime = time.Now()
		}

		if bestHeight < sm.syncPeer.LastBlock() {
			var locator blockchain.BlockLocator
			switch {
			case bestAdvanced:
				var err error
				locator, err = sm.chain.LatestBlockLocatorByHeader()
				if err != nil {
					log.Errorf("Failed to get block locator for the "+
						"latest block header: %v", err)
					return
				}

			case numHeaders == wire.MaxBlockHeadersPerMsg:
				// Continue a lower-work fork without counting known headers
				// as progress.
				lastHash := msg.Headers[numHeaders-1].BlockHash()
				locator = sm.chain.BlockLocatorFromHash(&lastHash)

			default:
				return
			}

			sm.syncPeer.PushGetHeadersMsg(locator, &zeroHash)
			return
		}
		if !bestAdvanced {
			return
		}
	}
	// Continue a full header batch even when the peer's advertised height
	// is stale. Use the received branch so a lower-work fork can advance.
	// Block requests still wait for the next checkpoint.
	if numHeaders == wire.MaxBlockHeadersPerMsg {
		checkpoint := sm.findNextHeaderCheckpoint(
			sm.chain.BestSnapshot().Height)
		if checkpoint != nil && sm.findNextHeaderCheckpoint(bestHeight) != nil {
			lastHash := msg.Headers[numHeaders-1].BlockHash()
			locator := sm.chain.BlockLocatorFromHash(&lastHash)
			peer.PushGetHeadersMsg(locator, &zeroHash)

			// A full batch can cross one checkpoint and stop before
			// the next. Download the proven blocks while the next
			// batch of headers is in flight.
			if bestHeight < checkpoint.Height {
				return
			}
		}
	}

	bestHeaderHash, bestHeaderHeight := sm.chain.BestHeader()
	if sm.headerSource != peer &&
		sm.findNextHeaderCheckpoint(
			sm.chain.BestSnapshot().Height) == nil {

		if sm.syncPeer == nil || sm.syncPeer == peer {
			sm.syncPeer = peer
			sm.ibdMode = true
			sm.lastProgressTime = time.Now()
			sm.startInvDrivenSync(peer)
		}
		return
	}
	log.Infof("downloaded headers to %v(%v) from peer %v "+
		"-- now fetching blocks",
		bestHeaderHash, bestHeaderHeight, hmsg.peer.String())
	sm.fetchHeaderBlocks(peer)
}

// handleNotFoundMsg handles notfound messages from all peers.
func (sm *SyncManager) handleNotFoundMsg(nfmsg *notFoundMsg) {
	peer := nfmsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received notfound message from unknown peer %s", peer)
		return
	}
	retries := make(map[*peerpkg.Peer][]*wire.InvVect)
	for _, inv := range nfmsg.notFound.InvList {
		// verify the hash was actually announced by the peer
		// before deleting from the global requested maps.
		switch inv.Type {
		case wire.InvTypeWitnessBlock:
			fallthrough
		case wire.InvTypeBlock:
			if _, exists := state.requestedBlocks[inv.Hash]; exists {
				delete(state.requestedBlocks, inv.Hash)
				request, exists := sm.requestedBlocks[inv.Hash]
				if exists && request.peer == peer {
					delete(sm.requestedBlocks, inv.Hash)
					addRequestRetry(retries, inv.Hash, request)
				}
			}

		case wire.InvTypeWitnessTx:
			fallthrough
		case wire.InvTypeTx:
			if _, exists := state.requestedTxns[inv.Hash]; exists {
				delete(state.requestedTxns, inv.Hash)
				request, exists := sm.requestedTxns[inv.Hash]
				if exists && request.peer == peer {
					delete(sm.requestedTxns, inv.Hash)
					addRequestRetry(retries, inv.Hash, request)
				}
			}
		}
	}
	sm.retryRequests(retries)
}

// haveInventory returns whether or not the inventory represented by the passed
// inventory vector is known.  This includes checking all of the various places
// inventory can be when it is in different states such as blocks that are part
// of the main chain, on a side chain, in the orphan pool, and transactions that
// are in the memory pool (either the main pool or orphan pool).
func (sm *SyncManager) haveInventory(invVect *wire.InvVect) (bool, error) {
	switch invVect.Type {
	case wire.InvTypeWitnessBlock:
		fallthrough
	case wire.InvTypeBlock:
		// Ask chain if the block is known to it in any form (main
		// chain, side chain, or orphan).
		return sm.chain.HaveBlock(&invVect.Hash)

	case wire.InvTypeWitnessTx:
		fallthrough
	case wire.InvTypeTx:
		// Ask the transaction memory pool if the transaction is known
		// to it in any form (main pool or orphan).
		if sm.txMemPool.HaveTransaction(&invVect.Hash) {
			return true, nil
		}

		// Check if the transaction exists from the point of view of the
		// end of the main chain.  Note that this is only a best effort
		// since it is expensive to check existence of every output and
		// the only purpose of this check is to avoid downloading
		// already known transactions.  Only the first two outputs are
		// checked because the vast majority of transactions consist of
		// two outputs where one is some form of "pay-to-somebody-else"
		// and the other is a change output.
		prevOut := wire.OutPoint{Hash: invVect.Hash}
		for i := uint32(0); i < 2; i++ {
			prevOut.Index = i
			entry, err := sm.chain.FetchUtxoEntry(prevOut)
			if err != nil {
				return false, err
			}
			if entry != nil && !entry.IsSpent() {
				return true, nil
			}
		}

		return false, nil
	}

	// The requested inventory is an unsupported type, so just claim
	// it is known to avoid requesting it.
	return true, nil
}

// handleInvMsg handles inv messages from all peers.
// We examine the inventory advertised by the remote peer and act accordingly.
func (sm *SyncManager) handleInvMsg(imsg *invMsg) {
	peer := imsg.peer
	state, exists := sm.peerStates[peer]
	if !exists {
		log.Warnf("Received inv message from unknown peer %s", peer)
		return
	}
	if !sm.peerAvailable(peer) {
		return
	}
	current := sm.current()

	// Attempt to find the final block in the inventory list.  There may
	// not be one.
	lastBlock := -1
	invVects := imsg.inv.InvList
	for i := len(invVects) - 1; i >= 0; i-- {
		if invVects[i].Type == wire.InvTypeBlock ||
			invVects[i].Type == wire.InvTypeWitnessBlock {
			lastBlock = i
			break
		}
	}
	if state.invDrivenSync && lastBlock >= 0 {
		if !sm.ibdMode && sm.syncPeer == nil {
			sm.syncPeer = peer
			sm.ibdMode = true
			sm.lastProgressTime = time.Now()
		}
		hash := invVects[lastBlock].Hash
		state.lastInvBlock = &hash
		state.lastInvFull = len(invVects) >= wire.MaxBlocksPerMsg
	}

	// If this inv contains a block announcement, and this isn't coming from
	// our current sync peer or we're current, then update the last
	// announced block for this peer. We'll use this information later to
	// update the heights of peers based on blocks we've accepted that they
	// previously announced.
	if lastBlock != -1 && (peer != sm.syncPeer || current) {
		peer.UpdateLastAnnouncedBlock(&invVects[lastBlock].Hash)
	}

	// Ignore invs from peers that aren't the sync peer if we are not
	// current. Helps prevent fetching a mass of orphans. When syncPeer
	// is nil, accept invs from any peer.
	if sm.syncPeer != nil && peer != sm.syncPeer && !current {
		return
	}
	checkpointPending := sm.findNextHeaderCheckpoint(
		sm.chain.BestSnapshot().Height) != nil
	if checkpointPending && !sm.ibdMode {
		for _, iv := range invVects {
			if iv.Type != wire.InvTypeBlock &&
				iv.Type != wire.InvTypeWitnessBlock {

				continue
			}

			locator, err := sm.chain.LatestBlockLocatorByHeader()
			if err == nil {
				peer.PushGetHeadersMsg(locator, &zeroHash)
			}
			break
		}
	}

	// If our chain is current and a peer announces a block we already
	// know of, then update their current block height.
	if lastBlock != -1 && current {
		blkHeight, err := sm.chain.BlockHeightByHash(&invVects[lastBlock].Hash)
		if err == nil {
			peer.UpdateLastBlockHeight(blkHeight)
		}
	}

	// Request the advertised inventory if we don't already have it.  Also,
	// request parent blocks of orphans if we receive one we already have.
	// Finally, attempt to detect potential stalls due to long side chains
	// we already have and request more blocks to prevent them.
	seen := make(map[wire.InvVect]struct{})
	for i, iv := range invVects {
		// Ignore unsupported inventory types.
		switch iv.Type {
		case wire.InvTypeBlock:
		case wire.InvTypeTx:
		case wire.InvTypeWitnessBlock:
		case wire.InvTypeWitnessTx:
		default:
			continue
		}
		if iv.Type == wire.InvTypeTx ||
			iv.Type == wire.InvTypeWitnessTx {

			if _, duplicate := seen[*iv]; duplicate {
				continue
			}
			seen[*iv] = struct{}{}
		}

		// Add the inventory to the cache of known inventory
		// for the peer.
		peer.AddKnownInventory(iv)

		// Do not fetch block inventory before the final checkpoint is
		// connected, even if the selected peer ended IBD at an earlier one.
		blockInv := iv.Type == wire.InvTypeBlock ||
			iv.Type == wire.InvTypeWitnessBlock
		if sm.ibdMode && !current &&
			(!state.invDrivenSync || !blockInv) ||
			checkpointPending && blockInv {

			continue
		}

		// Request the inventory if we don't already have it.
		haveInv, err := sm.haveInventory(iv)
		if err != nil {
			log.Warnf("Unexpected failure when checking for "+
				"existing inventory during inv message "+
				"processing: %v", err)
			continue
		}
		if !haveInv {
			if iv.Type == wire.InvTypeTx {
				// Skip the transaction if it has already been
				// rejected.
				if _, exists := sm.rejectedTxns[iv.Hash]; exists {
					continue
				}
			}

			// Ignore invs block invs from non-witness enabled
			// peers, as after segwit activation we only want to
			// download from peers that can provide us full witness
			// data for blocks.
			if !peer.IsWitnessEnabled() && iv.Type == wire.InvTypeBlock {
				continue
			}

			// Add it to the request queue.
			state.requestQueue = append(state.requestQueue, iv)
			continue
		}

		if iv.Type == wire.InvTypeBlock {
			// The block is an orphan block that we already have.
			// When the existing orphan was processed, it requested
			// the missing parent blocks.  When this scenario
			// happens, it means there were more blocks missing
			// than are allowed into a single inventory message.  As
			// a result, once this peer requested the final
			// advertised block, the remote peer noticed and is now
			// resending the orphan block as an available block
			// to signal there are more missing blocks that need to
			// be requested.
			if sm.chain.IsKnownOrphan(&iv.Hash) {
				// Request blocks starting at the latest known
				// up to the root of the orphan that just came
				// in.
				orphanRoot := sm.chain.GetOrphanRoot(&iv.Hash)
				locator, err := sm.chain.LatestBlockLocator()
				if err != nil {
					log.Errorf("PEER: Failed to get block "+
						"locator for the latest block: "+
						"%v", err)
					continue
				}
				peer.PushGetBlocksMsg(locator, orphanRoot)
				continue
			}

			// We already have the final block advertised by this
			// inventory message, so force a request for more.  This
			// should only happen if we're on a really long side
			// chain.
			if i == lastBlock {
				// Request blocks after this one up to the
				// final one the remote peer knows about (zero
				// stop hash).
				locator := sm.chain.BlockLocatorFromHash(&iv.Hash)
				peer.PushGetBlocksMsg(locator, &zeroHash)
			}
		}
	}

	// Request as much as possible at once.  Anything that won't fit into
	// the request will be requested on the next inv message.
	numRequested := 0
	gdmsg := wire.NewMsgGetData()
	requestQueue := state.requestQueue
	for len(requestQueue) != 0 {
		iv := requestQueue[0]
		requestQueue[0] = nil
		requestQueue = requestQueue[1:]

		switch iv.Type {
		case wire.InvTypeWitnessBlock:
			fallthrough
		case wire.InvTypeBlock:
			// Request the block if there is not already a pending
			// request.
			if _, exists := sm.requestedBlocks[iv.Hash]; !exists {
				// Keep the peer map a superset of its global requests
				// so disconnect cleanup releases them all.
				if len(state.requestedBlocks) >= maxRequestedBlocks {
					continue
				}
				if len(sm.requestedBlocks) >= maxRequestedBlocks {
					continue
				}
				sm.requestedBlocks[iv.Hash] = inFlightRequest{
					peer: peer, requestedAt: time.Now(),
				}
				state.requestedBlocks[iv.Hash] = struct{}{}

				if peer.IsWitnessEnabled() {
					iv.Type = wire.InvTypeWitnessBlock
				}

				gdmsg.AddInvVect(iv)
				numRequested++
			} else {
				request := sm.requestedBlocks[iv.Hash]
				if request.peer != peer &&
					!sm.peerAvailable(request.backup) {
					request.backup = peer
					request.backupType = iv.Type
					sm.requestedBlocks[iv.Hash] = request
				}
			}

		case wire.InvTypeWitnessTx:
			fallthrough
		case wire.InvTypeTx:
			// Request the transaction if there is not already a
			// pending request.
			if _, exists := sm.requestedTxns[iv.Hash]; !exists {
				if len(state.requestedTxns) >= maxRequestedTxns {
					continue
				}
				if len(sm.requestedTxns) >= maxRequestedTxns {
					continue
				}
				sm.requestedTxns[iv.Hash] = inFlightRequest{
					peer: peer, requestedAt: time.Now(),
				}
				state.requestedTxns[iv.Hash] = struct{}{}

				// If the peer is capable, request the txn
				// including all witness data.
				if peer.IsWitnessEnabled() {
					iv.Type = wire.InvTypeWitnessTx
				}

				gdmsg.AddInvVect(iv)
				numRequested++
			} else {
				request := sm.requestedTxns[iv.Hash]
				if request.peer != peer &&
					!sm.peerAvailable(request.backup) {
					request.backup = peer
					request.backupType = iv.Type
					sm.requestedTxns[iv.Hash] = request
				}
			}
		}

		if numRequested >= wire.MaxInvPerMsg {
			break
		}
	}
	state.requestQueue = requestQueue
	if len(gdmsg.InvList) > 0 {
		peer.QueueMessage(gdmsg, nil)
	}
}

// blockHandler is the main handler for the sync manager.  It must be run as a
// goroutine.  It processes block and inv messages in a separate goroutine
// from the peer handlers so the block (MsgBlock) messages are handled by a
// single thread without needing to lock memory data structures.  This is
// important because the sync manager controls which blocks are needed and how
// the fetching should proceed.
func (sm *SyncManager) blockHandler() {
	stallTicker := time.NewTicker(stallSampleInterval)
	defer stallTicker.Stop()

out:
	for {
		select {
		case m := <-sm.msgChan:
			switch msg := m.(type) {
			case *newPeerMsg:
				sm.handleNewPeerMsg(msg.peer)

			case *txMsg:
				sm.handleTxMsg(msg)
				msg.reply <- struct{}{}

			case *blockMsg:
				sm.handleBlockMsg(msg)
				msg.reply <- struct{}{}

			case *invMsg:
				sm.handleInvMsg(msg)

			case *headersMsg:
				sm.handleHeadersMsg(msg)

			case *notFoundMsg:
				sm.handleNotFoundMsg(msg)

			case *donePeerMsg:
				sm.handleDonePeerMsg(msg.peer)

			case getSyncPeerMsg:
				var peerID int32
				if sm.syncPeer != nil {
					peerID = sm.syncPeer.ID()
				}
				msg.reply <- peerID

			case processBlockMsg:
				_, isOrphan, err := sm.chain.ProcessBlock(
					msg.block, msg.flags)
				if err != nil {
					msg.reply <- processBlockResponse{
						isOrphan: false,
						err:      err,
					}
				}

				msg.reply <- processBlockResponse{
					isOrphan: isOrphan,
					err:      nil,
				}

			case isCurrentMsg:
				msg.reply <- sm.current()

			case pauseMsg:
				// Wait until the sender unpauses the manager.
				<-msg.unpause

			default:
				log.Warnf("Invalid message type in block "+
					"handler: %T", msg)
			}

		case <-stallTicker.C:
			sm.handleStallSample()

		case <-sm.quit:
			break out
		}
	}

	log.Debug("Block handler shutting down: flushing blockchain caches...")
	if err := sm.chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
		log.Errorf("Error while flushing blockchain caches: %v", err)
	}

	sm.wg.Done()
	log.Trace("Block handler done")
}

// handleBlockchainNotification handles notifications from blockchain.  It does
// things such as request orphan block parents and relay accepted blocks to
// connected peers.
func (sm *SyncManager) handleBlockchainNotification(notification *blockchain.Notification) {
	switch notification.Type {
	// A block has been accepted into the block chain.  Relay it to other
	// peers.
	case blockchain.NTBlockAccepted:
		// Don't relay if we are not current. Other peers that are
		// current should already know about it.
		if !sm.current() {
			return
		}

		block, ok := notification.Data.(*btcutil.Block)
		if !ok {
			log.Warnf("Chain accepted notification is not a block.")
			break
		}

		// Generate the inventory vector and relay it.
		iv := wire.NewInvVect(wire.InvTypeBlock, block.Hash())
		sm.peerNotifier.RelayInventory(iv, block.MsgBlock().Header)

	// A block has been connected to the main block chain.
	case blockchain.NTBlockConnected:
		block, ok := notification.Data.(*btcutil.Block)
		if !ok {
			log.Warnf("Chain connected notification is not a block.")
			break
		}

		sm.rewindTop.Store(0)

		// A disconnect can repopulate the pool before we catch up.
		isCurrent := sm.current()
		if !isCurrent && sm.txMemPool.IsEmpty() {
			return
		}

		// Remove all of the transactions (except the coinbase)
		// in the connected block from the transaction pool.
		// Secondly, remove any transactions which are now
		// double spends as a result of these new transactions.
		// Finally, remove any transaction that is no longer an
		// orphan. Transactions which depend on a confirmed
		// transaction are NOT removed recursively because they
		// are still valid.
		for _, tx := range block.Transactions()[1:] {
			sm.txMemPool.RemoveTransaction(tx, false)
			sm.txMemPool.RemoveDoubleSpends(tx)
			sm.txMemPool.RemoveOrphan(tx)
			sm.peerNotifier.TransactionConfirmed(tx)
			acceptedTxs := sm.txMemPool.ProcessOrphans(tx)
			sm.peerNotifier.AnnounceNewTransactions(acceptedTxs)
		}

		// Register block with the fee estimator only when caught up;
		// during catch-up or IBD the estimator sample is not useful.
		if isCurrent && sm.feeEstimator != nil {
			err := sm.feeEstimator.RegisterBlock(block)

			// If an error is somehow generated then the fee
			// estimator has entered an invalid state. Since it
			// doesn't know how to recover, create a new one.
			if err != nil {
				sm.feeEstimator = mempool.NewFeeEstimator(
					mempool.DefaultEstimateFeeMaxRollback,
					mempool.DefaultEstimateFeeMinRegisteredBlocks)
			}
		}

	// A block has been disconnected from the main block chain.
	case blockchain.NTBlockDisconnected:
		block, ok := notification.Data.(*btcutil.Block)
		if !ok {
			log.Warnf("Chain disconnected notification is not a block.")
			break
		}

		sm.rewindTop.CompareAndSwap(0, block.Height())
		if sm.rewindTop.Load()-block.Height() < maxResurrectDepth {
			// Reinsert all of the transactions (except the
			// coinbase) into the transaction pool.
			for _, tx := range block.Transactions()[1:] {
				_, _, err := sm.txMemPool.MaybeAcceptTransaction(
					tx, false, false)
				if err != nil {
					// Remove the transaction and all
					// transactions that depend on it if it
					// wasn't accepted into the transaction
					// pool.
					sm.txMemPool.RemoveTransaction(tx, true)
				}
			}
		} else {
			// The rewind is too deep to keep the transactions of
			// this block.  What spends their outputs, including
			// those of the coinbase, can no longer be mined.
			for _, tx := range block.Transactions() {
				sm.txMemPool.RemoveTransaction(tx, true)
			}
		}

		// Rollback previous block recorded by the fee estimator.
		if sm.feeEstimator != nil {
			sm.feeEstimator.Rollback(block.Hash())
		}
	}
}

// NewPeer informs the sync manager of a newly active peer.
func (sm *SyncManager) NewPeer(peer *peerpkg.Peer) {
	// Ignore if we are shutting down.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}
	sm.msgChan <- &newPeerMsg{peer: peer}
}

// QueueTx adds the passed transaction message and peer to the block handling
// queue. Responds to the done channel argument after the tx message is
// processed.
func (sm *SyncManager) QueueTx(tx *btcutil.Tx, peer *peerpkg.Peer, done chan struct{}) {
	// Don't accept more transactions if we're shutting down.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		done <- struct{}{}
		return
	}

	sm.msgChan <- &txMsg{tx: tx, peer: peer, reply: done}
}

// QueueBlock adds the passed block message and peer to the block handling
// queue. Responds to the done channel argument after the block message is
// processed.
func (sm *SyncManager) QueueBlock(block *btcutil.Block, peer *peerpkg.Peer, done chan struct{}) {
	// Don't accept more blocks if we're shutting down.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		done <- struct{}{}
		return
	}

	sm.msgChan <- &blockMsg{block: block, peer: peer, reply: done}
}

// QueueInv adds the passed inv message and peer to the block handling queue.
func (sm *SyncManager) QueueInv(inv *wire.MsgInv, peer *peerpkg.Peer) {
	// No channel handling here because peers do not need to block on inv
	// messages.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}

	sm.msgChan <- &invMsg{inv: inv, peer: peer}
}

// QueueHeaders adds the passed headers message and peer to the block handling
// queue.
func (sm *SyncManager) QueueHeaders(headers *wire.MsgHeaders, peer *peerpkg.Peer) {
	// No channel handling here because peers do not need to block on
	// headers messages.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}

	sm.msgChan <- &headersMsg{headers: headers, peer: peer}
}

// QueueNotFound adds the passed notfound message and peer to the block handling
// queue.
func (sm *SyncManager) QueueNotFound(notFound *wire.MsgNotFound, peer *peerpkg.Peer) {
	// No channel handling here because peers do not need to block on
	// reject messages.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}

	sm.msgChan <- &notFoundMsg{notFound: notFound, peer: peer}
}

// DonePeer informs the blockmanager that a peer has disconnected.
func (sm *SyncManager) DonePeer(peer *peerpkg.Peer) {
	// Ignore if we are shutting down.
	if atomic.LoadInt32(&sm.shutdown) != 0 {
		return
	}

	sm.msgChan <- &donePeerMsg{peer: peer}
}

// Start begins the core block handler which processes block and inv messages.
func (sm *SyncManager) Start() {
	// Already started?
	if atomic.AddInt32(&sm.started, 1) != 1 {
		return
	}

	log.Trace("Starting sync manager")
	sm.wg.Add(1)
	go sm.blockHandler()
}

// Stop gracefully shuts down the sync manager by stopping all asynchronous
// handlers and waiting for them to finish.
func (sm *SyncManager) Stop() error {
	if atomic.AddInt32(&sm.shutdown, 1) != 1 {
		log.Warnf("Sync manager is already in the process of " +
			"shutting down")
		return nil
	}

	log.Infof("Sync manager shutting down")
	close(sm.quit)
	sm.wg.Wait()
	return nil
}

// SyncPeerID returns the ID of the current sync peer, or 0 if there is none.
func (sm *SyncManager) SyncPeerID() int32 {
	reply := make(chan int32)
	sm.msgChan <- getSyncPeerMsg{reply: reply}
	return <-reply
}

// ProcessBlock makes use of ProcessBlock on an internal instance of a block
// chain.
func (sm *SyncManager) ProcessBlock(block *btcutil.Block, flags blockchain.BehaviorFlags) (bool, error) {
	reply := make(chan processBlockResponse, 1)
	sm.msgChan <- processBlockMsg{block: block, flags: flags, reply: reply}
	response := <-reply
	return response.isOrphan, response.err
}

// IsCurrent returns whether or not the sync manager believes it is synced with
// the connected peers.
func (sm *SyncManager) IsCurrent() bool {
	reply := make(chan bool)
	sm.msgChan <- isCurrentMsg{reply: reply}
	return <-reply
}

// Pause pauses the sync manager until the returned channel is closed.
//
// Note that while paused, all peer and block processing is halted.  The
// message sender should avoid pausing the sync manager for long durations.
func (sm *SyncManager) Pause() chan<- struct{} {
	c := make(chan struct{})
	sm.msgChan <- pauseMsg{c}
	return c
}

// New constructs a new SyncManager. Use Start to begin processing asynchronous
// block, tx, and inv updates.
func New(config *Config) (*SyncManager, error) {
	sm := SyncManager{
		peerNotifier:    config.PeerNotifier,
		chain:           config.Chain,
		txMemPool:       config.TxMemPool,
		chainParams:     config.ChainParams,
		rejectedTxns:    make(map[chainhash.Hash]struct{}),
		requestedTxns:   make(map[chainhash.Hash]inFlightRequest),
		requestedBlocks: make(map[chainhash.Hash]inFlightRequest),
		peerStates:      make(map[*peerpkg.Peer]*peerSyncState),
		progressLogger:  newBlockProgressLogger("Processed", log),
		msgChan:         make(chan interface{}, config.MaxPeers*3),
		quit:            make(chan struct{}),
		feeEstimator:    config.FeeEstimator,
	}

	if config.DisableCheckpoints {
		log.Info("Checkpoints are disabled")
	}

	sm.chain.Subscribe(sm.handleBlockchainNotification)

	return &sm, nil
}
