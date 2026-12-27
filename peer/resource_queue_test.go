package peer

import (
	"encoding/binary"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// TestInventoryRetentionBound exercises public inventory admission while
// the trickle timer has not fired and the peer has not yet learned any hashes.
func TestInventoryRetentionBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewInboundPeer(&Config{TrickleInterval: time.Hour})
		atomic.StoreInt32(&p.connected, 1)
		p.versionKnown = true
		go p.queueHandler()
		defer func() {
			p.Disconnect()
			<-p.queueQuit
		}()

		for i := 0; i <= 50000; i++ {
			var hash chainhash.Hash
			binary.LittleEndian.PutUint32(hash[:], uint32(i))
			p.QueueInventory(wire.NewInvVect(wire.InvTypeTx, &hash))
		}
		synctest.Wait()
		if p.Connected() {
			t.Fatal("peer retained more than 50 full trickle batches without applying an inventory bound")
		}
	})
}

// TestBlockedEnqueueTeardown checks that a sender already blocked on a
// full output channel observes disconnect even if no queue drainer remains.
func TestBlockedEnqueueTeardown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewInboundPeer(&Config{})
		atomic.StoreInt32(&p.connected, 1)
		for i := 0; i < outputBufferSize; i++ {
			p.QueueMessage(wire.NewMsgPong(uint64(i)), nil)
		}
		finished := make(chan struct{})
		go func() {
			p.QueueMessage(wire.NewMsgPong(1000), nil)
			close(finished)
		}()
		synctest.Wait()
		p.Disconnect()
		synctest.Wait()
		select {
		case <-finished:
		default:
			t.Error("enqueue remained blocked after disconnect")
			<-p.outputQueue
			<-finished
		}
	})
}
