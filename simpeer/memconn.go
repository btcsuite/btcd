package simpeer

import (
	"io"
	"net"
	"sync"
	"time"
)

// memConn is an in-memory, buffered replacement for net.Pipe.
//
// net.Pipe is synchronous: Write blocks until the other end Reads, which
// deadlocked the peer handshake (both peers write sendaddrv2 at the same
// time — writer waits for writer, nobody reads).
//
// memConn behaves like a socket instead: Write appends the bytes to the
// peer's inbox and returns immediately. No reader is required at write time.
// The inbox is also where raw frames are written for the malformed fault.
//
// Both ends share one pair state (a mutex and a single closed flag): closing
// either end tears down the whole pipe. Pair.Close closes both ends anyway.
type memConn struct {
	pair *memPair
	peer *memConn // the other end
	addr net.Addr // fake TCP address, see newMemConns

	// inbox holds bytes the peer wrote to us. Guarded by pair.mu.
	inbox []byte

	// muted drops every write on this end silently (the "never-reply"
	// fault). Guarded by pair.mu.
	muted bool

	// sig wakes a Read that is waiting for data. Buffered (size 1) so a
	// signal sent while the reader is busy is parked, not lost. Writers do
	// a non-blocking send, so Write never waits for the reader.
	sig chan struct{}
}

type memPair struct {
	mu     sync.Mutex
	closed bool
}

// newMemConns returns the two ends of one in-memory connection.
//
// The fake *net.TCPAddr addresses are required: a raw pipe address ("pipe")
// fails net.SplitHostPort in newNetAddress and the inbound peer then
// disconnects itself inside AssociateConnection.
func newMemConns() (*memConn, *memConn) {
	pair := &memPair{}

	localAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18333}
	remoteAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18334}

	local := &memConn{
		pair: pair,
		addr: localAddr,
		sig:  make(chan struct{}, 1),
	}
	remote := &memConn{
		pair: pair,
		addr: remoteAddr,
		sig:  make(chan struct{}, 1),
	}
	local.peer = remote
	remote.peer = local

	return local, remote
}

func (c *memConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	for {
		c.pair.mu.Lock()
		if len(c.inbox) > 0 {
			n := copy(p, c.inbox)
			c.inbox = c.inbox[n:]
			c.pair.mu.Unlock()
			return n, nil
		}
		closed := c.pair.closed
		c.pair.mu.Unlock()

		if closed {
			return 0, io.EOF
		}

		// Wait for the doorbell. A stale signal is harmless: the loop
		// rechecks the inbox before sleeping again.
		<-c.sig
	}
}

func (c *memConn) Write(p []byte) (int, error) {
	c.pair.mu.Lock()
	if c.pair.closed {
		c.pair.mu.Unlock()
		return 0, net.ErrClosed
	}
	if c.muted {
		// Black hole: report success, deliver nothing ("never-reply").
		c.pair.mu.Unlock()
		return len(p), nil
	}
	c.peer.inbox = append(c.peer.inbox, p...)
	c.pair.mu.Unlock()

	// Ring the peer's doorbell without waiting for it. If a signal is
	// already parked the default branch drops this one; the bytes are in
	// the inbox either way and the reader rechecks on wake-up.
	select {
	case c.peer.sig <- struct{}{}:
	default:
	}

	return len(p), nil
}

func (c *memConn) Close() error {
	c.pair.mu.Lock()
	if c.pair.closed {
		c.pair.mu.Unlock()
		return nil
	}
	c.pair.closed = true
	c.pair.mu.Unlock()

	// Wake both readers so they observe EOF instead of sleeping forever.
	for _, end := range []*memConn{c, c.peer} {
		select {
		case end.sig <- struct{}{}:
		default:
		}
	}

	return nil
}

// setMuted turns the silent-drop fault on or off for this end.
func (c *memConn) setMuted(muted bool) {
	c.pair.mu.Lock()
	c.muted = muted
	c.pair.mu.Unlock()
}

func (c *memConn) LocalAddr() net.Addr  { return c.addr }
func (c *memConn) RemoteAddr() net.Addr { return c.peer.addr }

func (c *memConn) SetDeadline(t time.Time) error      { return nil }
func (c *memConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *memConn) SetWriteDeadline(t time.Time) error { return nil }
