package simpeer

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
)

// TestSimPeerPingPong tests a round trip through the real peer code: an
// injected ping makes Local's ping handler reply with a pong, which is
// observed on the Sent channel.
func TestSimPeerPingPong(t *testing.T) {
	// Create the pair with default options. The version/verack handshake
	// completes inside New before it returns.
	sim, err := New(nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sim.Close() // both ends, both goroutines, one call

	// Inject a ping from the remote side. Send returns once the bytes have
	// been written.
	if err := sim.Send(wire.NewMsgPing(42)); err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Observe: Local's handler replies with pong(42). Sent carries
	// everything Local writes — including handshake messages such as
	// version and verack — so drain until the pong arrives. The select
	// timeout avoids sleeping, and t.Fatal is safe because this is the
	// test's own goroutine.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-sim.Sent:
			pong, ok := msg.(*wire.MsgPong)
			if !ok {
				t.Logf("skipping %q", msg.Command())
				continue
			}
			if pong.Nonce != 42 {
				t.Fatalf("pong nonce = %d, want 42", pong.Nonce)
			}
			return
		case <-deadline:
			t.Fatal("no pong within 2s")
		}
	}
}

// This test also covers the default config: the peer only replies to pings
// above BIP0031Version, so New's default ProtocolVersion must be modern or
// the round trip silently stops working.

func TestSimPeerInvInjection(t *testing.T) {
	// Listeners must exist before the peer is created (they are part of
	// peer.Config), so they are passed through Options.LocalConfig.
	invSeen := make(chan *wire.MsgInv, 1)
	sim, err := New(&Options{
		LocalConfig: &peer.Config{
			Listeners: peer.MessageListeners{
				OnInv: func(p *peer.Peer, msg *wire.MsgInv) {
					invSeen <- msg
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sim.Close()

	// Build an inv announcing one transaction.
	msg := wire.NewMsgInv()
	hash := &chainhash.Hash{1, 2, 3}
	msg.AddInvVect(wire.NewInvVect(wire.InvTypeTx, hash))

	// Inject it with Send.
	if err := sim.Send(msg); err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Wait for the inv and check that it carries exactly one entry.
	select {
	case inv := <-invSeen:
		if len(inv.InvList) != 1 {
			t.Fatalf("inv carries %d entries, want 1", len(inv.InvList))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no inv within 2s")
	}
}

// TestSimPeerDuplicateFault tests the duplicate fault: arm the one-shot
// fault, inject one inv, and check that Local receives it twice.
func TestSimPeerDuplicateFault(t *testing.T) {
	// Channel holds TWO messages: the inv and its duplicate.
	invSeen := make(chan *wire.MsgInv, 2)
	sim, err := New(&Options{
		LocalConfig: &peer.Config{
			Listeners: peer.MessageListeners{
				OnInv: func(p *peer.Peer, msg *wire.MsgInv) {
					invSeen <- msg
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sim.Close()

	// Arm the one-shot duplicate fault: the next Send arrives twice.
	sim.DuplicateNext()

	msg := wire.NewMsgInv()
	hash := chainhash.Hash{1, 2, 3}
	msg.AddInvVect(wire.NewInvVect(wire.InvTypeTx, &hash))
	if err := sim.Send(msg); err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Both deliveries must carry the same single hash.
	deadline := time.After(2 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case inv := <-invSeen:
			if len(inv.InvList) != 1 {
				t.Fatalf("inv #%d carries %d entries, want 1",
					i, len(inv.InvList))
			}
			if inv.InvList[0].Hash != hash {
				t.Fatalf("inv #%d hash = %v, want %v",
					i, inv.InvList[0].Hash, hash)
			}
		case <-deadline:
			t.Fatalf("only %d inv(s) arrived within 2s, want 2", i)
		}
	}
}
