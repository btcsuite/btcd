package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestRejectedTransactionCompletesOwnRequest checks that a rejected transaction
// is remembered by wtxid and completes the request of the peer that sends it.
func TestRejectedTransactionCompletesOwnRequest(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, chain, pool, _, cleanup := setupMempoolSyncManager(t, &params, noopPeerNotifier{})
	defer cleanup()
	_, valid := setupMaturedSpendChain(t, chain, &params, time.Now().Add(-time.Hour).Truncate(time.Second))
	owner := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	hash := valid.TxHash()
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessTx, &hash)))
	sm.handleInvMsg(&invMsg{inv: inv, peer: owner})
	require.Same(t, owner, sm.requestedTxns[hash].peer)

	bad := valid.Copy()
	bad.TxIn[0].Witness = wire.TxWitness{[]byte{1}}
	sm.handleTxMsg(&txMsg{tx: btcutil.NewTx(bad), peer: owner})
	require.False(t, pool.HaveTransaction(&hash))
	require.Contains(t, sm.rejectedTxns, bad.WitnessHash())
	require.NotContains(t, sm.requestedTxns, hash)
	require.NotContains(t, sm.peerStates[owner].requestedTxns, hash)
}

// TestUnsolicitedAcceptedTransactionCompletesOriginalOwner checks that useful
// data from any peer releases both global and original-owner accounting.
func TestUnsolicitedAcceptedTransactionCompletesOriginalOwner(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, chain, pool, _, cleanup := setupMempoolSyncManager(t, &params, noopPeerNotifier{})
	defer cleanup()
	_, valid := setupMaturedSpendChain(t, chain, &params, time.Now().Add(-time.Hour).Truncate(time.Second))
	owner := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	other := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	hash := valid.TxHash()
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessTx, &hash)))
	sm.handleInvMsg(&invMsg{inv: inv, peer: owner})
	require.Same(t, owner, sm.requestedTxns[hash].peer)
	sm.handleTxMsg(&txMsg{tx: btcutil.NewTx(valid), peer: other})
	require.True(t, pool.HaveTransaction(&hash))
	require.NotContains(t, sm.requestedTxns, hash)
	require.NotContains(t, sm.peerStates[owner].requestedTxns, hash)
	require.NotContains(t, sm.peerStates[other].requestedTxns, hash)
	sm.handleTxMsg(&txMsg{tx: btcutil.NewTx(valid.Copy()), peer: other})
	require.True(t, pool.HaveTransaction(&hash))
}

// TestRejectedTransactionAsksNextAnnouncer checks that another peer that
// announced a transaction is asked for it when the first one's answer is
// rejected.
func TestRejectedTransactionAsksNextAnnouncer(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, chain, pool, _, cleanup := setupMempoolSyncManager(t, &params, noopPeerNotifier{})
	defer cleanup()
	_, valid := setupMaturedSpendChain(t, chain, &params, time.Now().Add(-time.Hour).Truncate(time.Second))
	first := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	second := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	hash := valid.TxHash()
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessTx, &hash)))
	sm.handleInvMsg(&invMsg{inv: inv, peer: first})
	sm.handleInvMsg(&invMsg{inv: inv, peer: second})

	bad := valid.Copy()
	bad.TxIn[0].Witness = wire.TxWitness{[]byte{1}}
	sm.handleTxMsg(&txMsg{tx: btcutil.NewTx(bad), peer: first})
	require.Same(t, second, sm.requestedTxns[hash].peer)

	sm.handleTxMsg(&txMsg{tx: btcutil.NewTx(valid), peer: second})
	require.True(t, pool.HaveTransaction(&hash))
	require.NotContains(t, sm.requestedTxns, hash)
}

// TestRequestLimitPerPeer checks that one peer's announcements leave room for
// the requests of other peers.
func TestRequestLimitPerPeer(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, chain, _, _, cleanup := setupMempoolSyncManager(t, &params, noopPeerNotifier{})
	defer cleanup()
	setupMaturedSpendChain(t, chain, &params, time.Now().Add(-time.Hour).Truncate(time.Second))
	busy := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	other := newSyncCandidate(t, sm, chain.BestSnapshot().Height)

	many := wire.NewMsgInv()
	for i := range wire.MaxInvPerMsg {
		hash := schedulerHash(uint32(i + 1))
		require.NoError(t, many.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessBlock, &hash)))
	}
	sm.handleInvMsg(&invMsg{inv: many, peer: busy})
	require.Len(t, sm.requestedBlocks, maxRequestedPerPeer)

	next := schedulerHash(wire.MaxInvPerMsg + 1)
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessBlock, &next)))
	sm.handleInvMsg(&invMsg{inv: inv, peer: other})
	require.Same(t, other, sm.requestedBlocks[next].peer)
}

// TestRejectedBlockAsksNextAnnouncer checks that another peer that announced a
// block is asked for it when the first one's answer is rejected.
func TestRejectedBlockAsksNextAnnouncer(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, chain, _, _, cleanup := setupMempoolSyncManager(t, &params, noopPeerNotifier{})
	defer cleanup()
	setupMaturedSpendChain(t, chain, &params, time.Now().Add(-time.Hour).Truncate(time.Second))
	first := newSyncCandidate(t, sm, chain.BestSnapshot().Height)
	second := newSyncCandidate(t, sm, chain.BestSnapshot().Height)

	// A block that lists one transaction, sent with it twice. The header,
	// and so the hash, is that of the good block.
	best := chain.BestSnapshot()
	tip, err := chain.BlockByHash(&best.Hash)
	require.NoError(t, err)
	coinbase := tip.MsgBlock().Transactions[0].Copy()
	block := &wire.MsgBlock{Header: tip.MsgBlock().Header}
	block.Header.PrevBlock = best.Hash
	block.Header.Timestamp = block.Header.Timestamp.Add(time.Second)
	block.Header.MerkleRoot = coinbase.TxHash()
	require.True(t, solveTestBlock(&block.Header, &params))
	block.Transactions = []*wire.MsgTx{coinbase, coinbase.Copy()}
	hash := block.BlockHash()

	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessBlock, &hash)))
	sm.handleInvMsg(&invMsg{inv: inv, peer: first})
	sm.handleInvMsg(&invMsg{inv: inv, peer: second})
	require.Same(t, first, sm.requestedBlocks[hash].peer)

	sm.handleBlockMsg(&blockMsg{block: btcutil.NewBlock(block), peer: first})
	require.Same(t, second, sm.requestedBlocks[hash].peer)
}

// TestRequestRefillInBatches checks that a peer at its limit is asked for more
// a batch at a time.
func TestRequestRefillInBatches(t *testing.T) {
	params := chaincfg.RegressionNetParams
	sm, cleanup := makeMockSyncManager(t, &params)
	defer cleanup()
	p := newSyncCandidate(t, sm, 0)
	sm.peerRequestLimit = 10

	claim := func(n uint32) bool {
		hash := schedulerHash(n)
		claimed, _ := sm.claimRequest(p, wire.NewInvVect(wire.InvTypeWitnessBlock, &hash))
		return claimed
	}
	release := func(n uint32) {
		delete(sm.requestedBlocks, schedulerHash(n))
		delete(sm.peerStates[p].requestedBlocks, schedulerHash(n))
	}
	for i := uint32(1); i <= 10; i++ {
		require.True(t, claim(i))
	}
	release(1)
	require.False(t, claim(11), "asked again for a single free slot")
	release(2)
	require.True(t, claim(11))
	require.True(t, claim(12))
	require.False(t, claim(13))
}
