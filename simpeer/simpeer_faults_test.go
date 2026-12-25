package simpeer

import (
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
)

// invWithHash builds a one-entry inv announcing hash.
func invWithHash(hash chainhash.Hash) *wire.MsgInv {
	msg := wire.NewMsgInv()
	msg.AddInvVect(wire.NewInvVect(wire.InvTypeTx, &hash))
	return msg
}

// newInvPair builds a pair whose Local peer reports received invs.
func newInvPair(t *testing.T) (*Pair, chan *wire.MsgInv) {
	t.Helper()

	invSeen := make(chan *wire.MsgInv, 4)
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
	t.Cleanup(func() { _ = sim.Close() })

	return sim, invSeen
}

func TestSimPeerFailConnect(t *testing.T) {
	sim, err := New(&Options{FailConnect: true})
	if !errors.Is(err, ErrConnectFailed) {
		t.Fatalf("New err = %v, want ErrConnectFailed", err)
	}
	if sim != nil {
		t.Fatal("New returned a non-nil pair on fail-connect")
	}
}

func TestSimPeerDropFault(t *testing.T) {
	sim, invSeen := newInvPair(t)

	droppedHash := chainhash.Hash{0xaa}
	keptHash := chainhash.Hash{0xbb}

	sim.DropNext()
	if err := sim.Send(invWithHash(droppedHash)); err != nil {
		t.Fatalf("Send dropped: %v", err)
	}
	if err := sim.Send(invWithHash(keptHash)); err != nil {
		t.Fatalf("Send kept: %v", err)
	}

	select {
	case inv := <-invSeen:
		if len(inv.InvList) != 1 || inv.InvList[0].Hash != keptHash {
			t.Fatalf("first delivered inv = %v, want hash %v",
				inv.InvList, keptHash)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("kept inv never arrived within 2s")
	}

	// Delivery is ordered: the dropped inv can no longer show up.
	select {
	case inv := <-invSeen:
		t.Fatalf("dropped inv arrived: %v", inv.InvList)
	default:
	}
}

func TestSimPeerDelayFault(t *testing.T) {
	sim, invSeen := newInvPair(t)

	const delay = 80 * time.Millisecond
	sim.DelayNext(delay)

	start := time.Now()
	if err := sim.Send(invWithHash(chainhash.Hash{1})); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if elapsed := time.Since(start); elapsed < delay {
		t.Fatalf("Send returned after %v, want >= %v", elapsed, delay)
	}

	select {
	case <-invSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed inv never arrived within 2s")
	}
}

func TestSimPeerOutOfOrderFault(t *testing.T) {
	sim, invSeen := newInvPair(t)

	firstHash := chainhash.Hash{1}
	secondHash := chainhash.Hash{2}
	if err := sim.SendOutOfOrder(invWithHash(firstHash),
		invWithHash(secondHash)); err != nil {
		t.Fatalf("SendOutOfOrder: %v", err)
	}

	want := []chainhash.Hash{secondHash, firstHash}
	for i, wantHash := range want {
		select {
		case inv := <-invSeen:
			if len(inv.InvList) != 1 || inv.InvList[0].Hash != wantHash {
				t.Fatalf("delivery %d = %v, want hash %v",
					i, inv.InvList, wantHash)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("delivery %d never arrived within 2s", i)
		}
	}
}

func TestSimPeerMalformedFault(t *testing.T) {
	sim, invSeen := newInvPair(t)

	sim.MalformedNext()
	if err := sim.Send(invWithHash(chainhash.Hash{1})); err != nil {
		t.Fatalf("Send: %v", err)
	}

	// A checksum mismatch makes Local's read loop disconnect.
	deadline := time.Now().Add(2 * time.Second)
	for sim.Local.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("Local still connected 2s after malformed frame")
		}
		time.Sleep(5 * time.Millisecond)
	}

	select {
	case inv := <-invSeen:
		t.Fatalf("malformed frame delivered to OnInv: %v", inv.InvList)
	default:
	}
}

func TestSimPeerEmptyMessage(t *testing.T) {
	sim, invSeen := newInvPair(t)

	if err := sim.Send(wire.NewMsgInv()); err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case inv := <-invSeen:
		if len(inv.InvList) != 0 {
			t.Fatalf("empty inv carries %d entries, want 0", len(inv.InvList))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("empty inv never arrived within 2s")
	}
}

func TestSimPeerLieMessage(t *testing.T) {
	sim, invSeen := newInvPair(t)

	fakeHash := chainhash.Hash{0xde, 0xad}
	if err := sim.Send(invWithHash(fakeHash)); err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case inv := <-invSeen:
		if len(inv.InvList) != 1 || inv.InvList[0].Hash != fakeHash {
			t.Fatalf("lie inv = %v, want hash %v", inv.InvList, fakeHash)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lie inv never arrived within 2s")
	}
}

func TestSimPeerMuteFault(t *testing.T) {
	pongs := make(chan *wire.MsgPong, 2)
	sim, err := New(&Options{
		LocalConfig: &peer.Config{
			Listeners: peer.MessageListeners{
				OnPong: func(p *peer.Peer, msg *wire.MsgPong) {
					pongs <- msg
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = sim.Close() })

	sim.Mute()

	// Local sends a ping itself: Remote receives it, but the pong it
	// writes back is swallowed by Mute.
	sim.Local.QueueMessage(wire.NewMsgPing(1), nil)
	select {
	case pong := <-pongs:
		t.Fatalf("pong nonce %d arrived while muted", pong.Nonce)
	case <-time.After(150 * time.Millisecond):
	}

	sim.Unmute()
	sim.Local.QueueMessage(wire.NewMsgPing(2), nil)
	select {
	case pong := <-pongs:
		if pong.Nonce != 2 {
			t.Fatalf("pong nonce = %d, want 2", pong.Nonce)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no pong after Unmute within 2s")
	}
}

func TestSimPeerDropConnection(t *testing.T) {
	sim, err := New(nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = sim.Close() })

	if err := sim.Send(wire.NewMsgPing(1)); err != nil {
		t.Fatalf("Send before drop: %v", err)
	}

	if err := sim.Drop(); err != nil {
		t.Fatalf("Drop: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for sim.Local.Connected() || sim.Remote.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("peers still connected 2s after Drop")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := sim.Send(wire.NewMsgPing(2)); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("Send after Drop err = %v, want ErrNotConnected", err)
	}
}
