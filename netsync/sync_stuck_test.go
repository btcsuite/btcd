// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// withPeer runs a test with a sync manager and one peer that claims the given
// height. The peer has a chain of five blocks, of which the manager has the
// first few.
func withPeer(t *testing.T, have int, claim int32,
	test func(s *simulation, p *simPeer)) {

	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Unix(1_800_000_000, 0)))

		params := chaincfg.RegressionNetParams
		params.Checkpoints = nil
		var chain simChain
		for h := int32(1); h <= 5; h++ {
			when := time.Now().Add(
				time.Duration(h-5) * time.Minute,
			)
			chain = chain.extend(t, &params, h, when, saltHonest)
		}

		sm, tearDown := makeMockSyncManager(t, &params)
		defer time.Sleep(time.Minute)
		defer tearDown()

		s := &simulation{
			t: t, sm: sm, params: &params, honest: chain,
			start: time.Now(),
		}
		defer func() {
			for _, p := range s.peers {
				p.local.Disconnect()
				p.remote.Disconnect()
			}
			synctest.Wait()
		}()
		for _, block := range chain[:have] {
			_, _, err := sm.chain.ProcessBlock(
				btcutil.NewBlock(block.MsgBlock()),
				blockchain.BFNone,
			)
			require.NoError(t, err)
		}
		s.connect(true, claim, chain)
		synctest.Wait()

		test(s, s.peers[0])
	})
}

// requestsOf returns the number of requests of each command that the peer has
// received since the last call.
func requestsOf(p *simPeer) map[string]int {
	synctest.Wait()

	counts := make(map[string]int)
	for _, msg := range p.take() {
		counts[msg.Command()]++
	}

	return counts
}

// TestSyncPeerAskedAgain checks that a peer picked a second time to sync from
// is asked again, although the request is the one it was sent before.
func TestSyncPeerAskedAgain(t *testing.T) {
	withPeer(t, 0, 5, func(s *simulation, p *simPeer) {
		require.Equal(t, 1, requestsOf(p)[wire.CmdGetHeaders])

		s.sm.updateSyncPeer(false)
		require.Equal(t, p.local, s.sm.syncPeer)
		require.Equal(t, 1, requestsOf(p)[wire.CmdGetHeaders])
	})
}

// TestSyncPeerNewBlock checks that a block announced by the sync peer is asked
// about when the peer has had nothing else to send.
func TestSyncPeerNewBlock(t *testing.T) {
	// The peer counts a block that it has not sent the header of yet, so
	// the sync goes on.
	withPeer(t, 0, 6, func(s *simulation, p *simPeer) {
		requestsOf(p)
		s.headers(p, s.honest)
		s.headers(p, nil)
		require.True(t, s.sm.ibdMode)
		requestsOf(p)

		next := s.honest.extend(
			t, s.params, 6, time.Now(), saltHonest,
		)
		s.inv(p, []*chainhash.Hash{next[5].Hash()})
		require.Equal(t, 1, requestsOf(p)[wire.CmdGetHeaders])

		s.headers(p, next[5:])
		require.Equal(t, 1, requestsOf(p)[wire.CmdGetData])
	})
}

// TestOrphanInventoryOneRequest checks that a message naming orphans over and
// over leads to one request for their parents.
func TestOrphanInventoryOneRequest(t *testing.T) {
	withPeer(t, 1, 1, func(s *simulation, p *simPeer) {
		// Two orphans whose missing parents differ.
		var names []*chainhash.Hash
		for _, block := range []*btcutil.Block{
			s.honest[2], s.honest[4],
		} {
			_, isOrphan, err := s.sm.chain.ProcessBlock(
				btcutil.NewBlock(block.MsgBlock()),
				blockchain.BFNone,
			)
			require.NoError(t, err)
			require.True(t, isOrphan)
			names = append(names, block.Hash())
		}
		requestsOf(p)

		var many []*chainhash.Hash
		for range 100 {
			many = append(many, names...)
		}
		s.inv(p, many)
		require.Equal(t, 1, requestsOf(p)[wire.CmdGetBlocks])
		require.True(t, p.local.Connected())
	})
}
