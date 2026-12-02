// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"strconv"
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
	first := wire.NewInvVect(wire.InvTypeTx, &firstHash)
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

// TestRelayInventoryKeepsBlockOrder checks that a child block cannot pass its
// parent while the relay channel is saturated.
func TestRelayInventoryKeepsBlockOrder(t *testing.T) {
	for trial := 0; trial < 32; trial++ {
		t.Run(strconv.Itoa(trial), func(t *testing.T) {
			s := &server{
				relayInv: make(chan relayMsg, 1),
				quit:     make(chan struct{}),
			}
			defer close(s.quit)
			firstHash := chainhash.Hash{0x65}
			s.RelayInventory(wire.NewInvVect(wire.InvTypeTx,
				&firstHash), nil)

			parentHash := chainhash.Hash{0x66}
			childHash := chainhash.Hash{0x67}
			parent := wire.NewInvVect(wire.InvTypeBlock, &parentHash)
			child := wire.NewInvVect(wire.InvTypeBlock, &childHash)
			s.RelayInventory(parent, nil)
			s.RelayInventory(child, nil)
			<-s.relayInv

			for _, want := range []*wire.InvVect{parent, child} {
				select {
				case msg := <-s.relayInv:
					require.Equal(t, want, msg.invVect)
				case <-time.After(time.Second):
					t.Fatal("queued block announcement was not sent")
				}
			}
		})
	}
}
