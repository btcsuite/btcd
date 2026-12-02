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
	second := wire.NewInvVect(wire.InvTypeBlock, &secondHash)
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
