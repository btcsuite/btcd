// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestReleasedBlockAskedOfSyncPeer checks that a block which another peer was
// asked for, and did not deliver, is then asked of the sync peer. The sync
// peer's header download passes over the block while it is in flight, and the
// other peer may be the only one that announced it, so nothing else would ask
// for it again.
func TestReleasedBlockAskedOfSyncPeer(t *testing.T) {
	tests := []struct {
		name string

		// release has the request given up in one of the ways it can.
		release func(sm *SyncManager, owner *peerpkg.Peer,
			block *wire.MsgBlock)
	}{
		{
			name: "expired",
			release: func(sm *SyncManager, _ *peerpkg.Peer,
				block *wire.MsgBlock) {

				hash := block.BlockHash()
				request := sm.requestedBlocks[hash]
				request.requestedAt = time.Now().Add(
					-maxRequestDuration - time.Second,
				)
				sm.requestedBlocks[hash] = request
				sm.handleStallSample()
			},
		},
		{
			name: "notfound",
			release: func(sm *SyncManager, owner *peerpkg.Peer,
				block *wire.MsgBlock) {

				hash := block.BlockHash()
				msg := wire.NewMsgNotFound()
				_ = msg.AddInvVect(wire.NewInvVect(
					wire.InvTypeBlock, &hash,
				))
				sm.handleNotFoundMsg(&notFoundMsg{
					notFound: msg, peer: owner,
				})
			},
		},
		{
			name: "disconnected",
			release: func(sm *SyncManager, owner *peerpkg.Peer,
				_ *wire.MsgBlock) {

				sm.handleDonePeerMsg(owner)
			},
		},
		{
			name: "rejected",
			release: func(sm *SyncManager, owner *peerpkg.Peer,
				block *wire.MsgBlock) {

				// The same header with a body that does not
				// match it.
				bad := &wire.MsgBlock{
					Header: block.Header,
					Transactions: []*wire.MsgTx{
						block.Transactions[0],
						block.Transactions[0],
					},
				}
				sm.handleBlockMsg(&blockMsg{
					block: btcutil.NewBlock(bad),
					peer:  owner,
				})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params := chaincfg.RegressionNetParams
			params.Checkpoints = nil
			sm, tearDown := makeMockSyncManager(t, &params)
			defer tearDown()

			blocks := addHeaderBlocks(t, sm, &params, 3)
			held := blocks[1].BlockHash()

			// Another peer has been asked for the second block.
			owner := newSyncCandidate(t, sm, 2)
			claimed, _ := sm.claimRequest(owner, wire.NewInvVect(
				wire.InvTypeBlock, &held,
			))
			require.True(t, claimed)

			syncPeer := newSyncCandidate(t, sm, 3)
			sm.syncPeer = syncPeer
			sm.ibdMode = true
			sm.lastProgressTime = time.Now()
			sm.fetchHeaderBlocks(syncPeer)
			requested := sm.peerStates[syncPeer].requestedBlocks
			require.Len(t, requested, 2)
			require.NotContains(t, requested, held)

			test.release(sm, owner, blocks[1])

			require.Same(t, syncPeer, sm.syncPeer)
			require.Contains(t, requested, held)
			require.Same(t, syncPeer, sm.requestedBlocks[held].peer)
		})
	}
}

// TestSyncPeerNotAskedAgainAtOnce checks that a block the sync peer itself
// failed to deliver is not asked of it again right away, which could go on
// without end.
func TestSyncPeerNotAskedAgainAtOnce(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	coinbase := createTestCoinbase(1, &params)
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  time.Now().Add(-time.Hour).Truncate(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))
	_, err := sm.chain.ProcessBlockHeader(&header, blockchain.BFNone, false)
	require.NoError(t, err)
	hash := header.BlockHash()

	syncPeer := newSyncCandidate(t, sm, 1)
	sm.syncPeer = syncPeer
	sm.ibdMode = true
	sm.lastProgressTime = time.Now()
	sm.fetchHeaderBlocks(syncPeer)
	require.Contains(t, sm.requestedBlocks, hash)

	msg := wire.NewMsgNotFound()
	require.NoError(t, msg.AddInvVect(wire.NewInvVect(
		wire.InvTypeBlock, &hash,
	)))
	sm.handleNotFoundMsg(&notFoundMsg{notFound: msg, peer: syncPeer})

	require.NotContains(t, sm.requestedBlocks, chainhash.Hash(hash))
}

// TestSyncPeerGetsTimeForTakenOverBlock checks that the sync peer is not dropped
// for stalling when the block that the chain needs next has only just become its
// to deliver, because the peer that was asked for it did not.
func TestSyncPeerGetsTimeForTakenOverBlock(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	blocks := addHeaderBlocks(t, sm, &params, 3)
	next := blocks[0].BlockHash()

	owner := newSyncCandidate(t, sm, 2)
	claimed, _ := sm.claimRequest(owner, wire.NewInvVect(
		wire.InvTypeBlock, &next,
	))
	require.True(t, claimed)

	syncPeer := newSyncCandidate(t, sm, 3)
	sm.syncPeer = syncPeer
	sm.ibdMode = true
	sm.fetchHeaderBlocks(syncPeer)

	// The request expires when the sync peer's time is up as well.
	sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
	request := sm.requestedBlocks[next]
	request.requestedAt = time.Now().Add(-maxRequestDuration - time.Second)
	sm.requestedBlocks[next] = request
	sm.handleStallSample()

	require.Same(t, syncPeer, sm.syncPeer)
	require.Contains(t, sm.peerStates[syncPeer].requestedBlocks, next)
}

// addHeaderBlocks gives the chain the headers of the first blocks past genesis,
// and returns the blocks, which it does not have.
func addHeaderBlocks(t *testing.T, sm *SyncManager, params *chaincfg.Params,
	count int32) []*wire.MsgBlock {

	t.Helper()
	var blocks []*wire.MsgBlock
	prev := *params.GenesisHash
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	for height := int32(1); height <= count; height++ {
		coinbase := createTestCoinbase(height, params)
		header := wire.BlockHeader{
			Version:    4,
			PrevBlock:  prev,
			MerkleRoot: coinbase.TxHash(),
			Timestamp: start.Add(
				time.Duration(height) * time.Second,
			),
			Bits: params.PowLimitBits,
		}
		require.True(t, solveTestBlock(&header, params))
		_, err := sm.chain.ProcessBlockHeader(
			&header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
		prev = header.BlockHash()
		blocks = append(blocks, &wire.MsgBlock{
			Header:       header,
			Transactions: []*wire.MsgTx{coinbase},
		})
	}

	return blocks
}
