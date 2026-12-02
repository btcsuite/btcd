// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestRelayInventoryDoesNotBlockOnFullQueue checks that peer handling can
// still reach the sync manager while the relay queue is saturated.
func TestRelayInventoryDoesNotBlockOnFullQueue(t *testing.T) {
	s := &server{relayInv: make(chan relayMsg, 1)}
	firstHash := chainhash.Hash{0x61}
	first := wire.NewInvVect(wire.InvTypeBlock, &firstHash)
	s.RelayInventory(first, nil)
	require.Len(t, s.relayInv, 1)

	secondHash := chainhash.Hash{0x62}
	second := wire.NewInvVect(wire.InvTypeTx, &secondHash)
	done := make(chan struct{})
	go func() {
		s.RelayInventory(second, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RelayInventory blocked on a full queue")
	}

	require.Equal(t, first, (<-s.relayInv).invVect)
}

// TestRelayInventoryKeepsBlockWhenQueueFull checks that a locally accepted
// block is still announced after the peer handler drains a saturated queue.
func TestRelayInventoryKeepsBlockWhenQueueFull(t *testing.T) {
	s := &server{
		relayInv: make(chan relayMsg, 1),
		quit:     make(chan struct{}),
	}
	defer close(s.quit)
	firstHash := chainhash.Hash{0x63}
	first := wire.NewInvVect(wire.InvTypeTx, &firstHash)
	s.RelayInventory(first, nil)

	blockHash := chainhash.Hash{0x64}
	block := wire.NewInvVect(wire.InvTypeBlock, &blockHash)
	done := make(chan struct{})
	go func() {
		s.RelayInventory(block, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("block relay blocked the caller")
	}

	require.Equal(t, first, (<-s.relayInv).invVect)
	select {
	case msg := <-s.relayInv:
		require.Equal(t, block, msg.invVect)
	case <-time.After(time.Second):
		t.Fatal("block announcement was lost after the queue drained")
	}
}
