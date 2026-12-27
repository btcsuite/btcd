package peer

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

type negotiationTestConn struct{ net.Conn }

func (c negotiationTestConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18444}
}
func (c negotiationTestConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18445}
}

// TestNegotiationFailureCompletesQueuedOutput exercises the public enqueue
// API while the production negotiation path has not started its queue writer.
func TestNegotiationFailureCompletesQueuedOutput(t *testing.T) {
	for _, failure := range []string{"disconnect", "eof", "timeout", "invalid_message"} {
		for _, doneKind := range []string{"nil", "buffered", "unbuffered"} {
			t.Run(fmt.Sprintf("%s/%s", failure, doneKind), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p, err := NewOutboundPeer(&Config{ChainParams: &chaincfg.RegressionNetParams}, "127.0.0.1:18445")
					if err != nil {
						t.Fatal(err)
					}
					local, remote := net.Pipe()
					defer func() { _ = remote.Close() }()
					failNow := make(chan struct{})
					if failure == "invalid_message" {
						go func() {
							_, _, err := wire.ReadMessage(remote, MaxProtocolVersion, chaincfg.RegressionNetParams.Net)
							if err != nil {
								return
							}
							<-failNow
							_ = wire.WriteMessage(remote, wire.NewMsgPing(1), MaxProtocolVersion, chaincfg.RegressionNetParams.Net)
							_, _, _ = wire.ReadMessage(remote, MaxProtocolVersion, chaincfg.RegressionNetParams.Net)
							_ = remote.Close()
						}()
					}
					p.AssociateConnection(negotiationTestConn{local})
					synctest.Wait()
					if !p.Connected() {
						t.Fatal("peer must still be negotiating when output is queued")
					}
					const count = 8
					callbacks := make([]chan struct{}, count)
					for i := range callbacks {
						if doneKind == "buffered" {
							callbacks[i] = make(chan struct{}, 2)
						}
						if doneKind == "unbuffered" {
							callbacks[i] = make(chan struct{})
						}
						p.QueueMessage(wire.NewMsgPing(uint64(i+2)), callbacks[i])
					}
					if got := atomic.LoadInt64(&p.pendingOutput); got != count {
						t.Fatalf("queued slots=%d want=%d", got, count)
					}
					switch failure {
					case "disconnect":
						p.Disconnect()
					case "eof":
						_ = remote.Close()
					case "timeout":
						time.Sleep(negotiateTimeout + time.Nanosecond)
					case "invalid_message":
						close(failNow)
					}
					synctest.Wait()
					if p.Connected() {
						t.Error("negotiation failure did not disconnect")
						p.Disconnect()
						synctest.Wait()
					}
					if got := atomic.LoadInt64(&p.pendingOutput); got != 0 {
						t.Errorf("negotiation failure retained %d output slots", got)
					}
					for i, ch := range callbacks {
						if ch == nil {
							continue
						}
						select {
						case <-ch:
						default:
							t.Errorf("message %d has no completion", i)
						}
						synctest.Wait()
						select {
						case <-ch:
							t.Errorf("message %d completed twice", i)
						default:
						}
					}
					if got := len(p.outputQueue); got != 0 {
						t.Errorf("failed negotiation retained %d queued messages", got)
					}
				})
			})
		}
	}
}

type negotiationBadAddr struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (a *negotiationBadAddr) Network() string { return "tcp" }
func (a *negotiationBadAddr) String() string {
	a.once.Do(func() { close(a.entered) })
	<-a.release
	return "127.0.0.1:bad-port"
}

type negotiationAddressConn struct {
	net.Conn
	addr net.Addr
}

func (c negotiationAddressConn) RemoteAddr() net.Addr { return c.addr }

// TestAssociationAddressFailureCompletesQueuedOutput covers a caller-supplied
// net.Conn whose address conversion fails after connection publication.
func TestAssociationAddressFailureCompletesQueuedOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, remote := net.Pipe()
		defer func() { _ = remote.Close() }()
		p := NewInboundPeer(&Config{ChainParams: &chaincfg.RegressionNetParams})
		addr := &negotiationBadAddr{entered: make(chan struct{}), release: make(chan struct{})}
		associated := make(chan struct{})
		go func() { p.AssociateConnection(negotiationAddressConn{Conn: local, addr: addr}); close(associated) }()
		<-addr.entered
		done := make(chan struct{}, 2)
		p.QueueMessage(wire.NewMsgPing(1), done)
		p.QueueMessage(wire.NewMsgPing(2), nil)
		if got := atomic.LoadInt64(&p.pendingOutput); got != 2 {
			t.Fatalf("queued slots=%d want=2", got)
		}
		close(addr.release)
		<-associated
		synctest.Wait()
		if p.Connected() {
			t.Error("bad address left peer connected")
		}
		if got := atomic.LoadInt64(&p.pendingOutput); got != 0 {
			t.Errorf("bad address retained %d slots", got)
		}
		if len(done) != 1 {
			t.Errorf("completion count=%d want=1", len(done))
		}
	})
}

// TestNegotiatingEnqueueDisconnectCompletionRace exercises existing post-send
// completion claims while failure cleanup races concurrent public producers.
func TestNegotiatingEnqueueDisconnectCompletionRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, err := NewOutboundPeer(&Config{ChainParams: &chaincfg.RegressionNetParams}, "127.0.0.1:18445")
		if err != nil {
			t.Fatal(err)
		}
		local, remote := net.Pipe()
		defer func() { _ = remote.Close() }()
		p.AssociateConnection(negotiationTestConn{local})
		synctest.Wait()
		const count = 16
		gate := make(chan struct{})
		var group sync.WaitGroup
		done := make([]chan struct{}, count)
		for i := range done {
			done[i] = make(chan struct{}, 2)
		}
		for i := 0; i < count; i++ {
			group.Add(1)
			go func(n int) { defer group.Done(); <-gate; p.QueueMessage(wire.NewMsgPing(uint64(n)), done[n]) }(i)
		}
		group.Add(1)
		go func() { defer group.Done(); <-gate; p.Disconnect() }()
		close(gate)
		group.Wait()
		synctest.Wait()
		for i, ch := range done {
			if got := len(ch); got != 1 {
				t.Errorf("message %d completion count=%d want=1", i, got)
			}
		}
		if got := atomic.LoadInt64(&p.pendingOutput); got != 0 {
			t.Errorf("teardown retained %d output slots", got)
		}
	})
}

// TestStallHandlerWaitsForBothIOHandlers checks that a permanently ready quit
// channel cannot stand in for the other handler's distinct termination event.
func TestStallHandlerWaitsForBothIOHandlers(t *testing.T) {
	for _, first := range []string{"input", "output"} {
		t.Run(first, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, err := NewOutboundPeer(&Config{ChainParams: &chaincfg.RegressionNetParams}, "127.0.0.1:18445")
				if err != nil {
					t.Fatal(err)
				}
				firstQuit, secondQuit := p.inQuit, p.outQuit
				if first == "output" {
					firstQuit, secondQuit = secondQuit, firstQuit
				}
				finished := make(chan struct{})
				close(firstQuit)
				go func() { p.stallHandler(); close(finished) }()
				synctest.Wait()
				select {
				case <-finished:
					t.Error("stall handler exited before both IO handlers stopped")
				default:
				}
				close(secondQuit)
				synctest.Wait()
				select {
				case <-finished:
				default:
					t.Error("stall handler did not exit after both IO handlers stopped")
				}
			})
		})
	}
}

type negotiationDelayedCloseConn struct {
	net.Conn
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *negotiationDelayedCloseConn) Close() error {
	c.once.Do(func() { close(c.entered) })
	<-c.release
	return c.Conn.Close()
}

// TestNegotiationDrainWaitsForDisconnectPublication exercises the production
// cleanup boundary while the winning Disconnect caller is still closing the
// connection. This directly observes the helper boundary, not a claimed full
// public producer interleaving between Connected and enqueue.
func TestNegotiationDrainWaitsForDisconnectPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, err := NewOutboundPeer(&Config{ChainParams: &chaincfg.RegressionNetParams}, "127.0.0.1:18445")
		if err != nil {
			t.Fatal(err)
		}
		local, remote := net.Pipe()
		defer func() { _ = remote.Close() }()
		conn := &negotiationDelayedCloseConn{Conn: negotiationTestConn{local}, entered: make(chan struct{}), release: make(chan struct{})}
		p.AssociateConnection(conn)
		synctest.Wait()
		done := make(chan struct{}, 2)
		p.QueueMessage(wire.NewMsgPing(1), done)
		winnerReturned := make(chan struct{})
		go func() { p.Disconnect(); close(winnerReturned) }()
		<-conn.entered
		cleaned := make(chan struct{})
		go func() { p.Disconnect(); p.drainNegotiationOutput(); close(cleaned) }()
		synctest.Wait()
		select {
		case <-cleaned:
			t.Error("cleanup observed an empty queue before quit publication")
		default:
		}
		select {
		case <-p.quit:
			t.Error("winning Disconnect published quit before delayed Close returned")
		default:
		}
		close(conn.release)
		<-winnerReturned
		synctest.Wait()
		select {
		case <-cleaned:
		default:
			t.Error("cleanup did not finish after quit publication")
		}
		if got := len(done); got != 1 {
			t.Errorf("completion count=%d want=1", got)
		}
		if got := atomic.LoadInt64(&p.pendingOutput); got != 0 {
			t.Errorf("completion retained %d slots", got)
		}
	})
}
