// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package peer

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

type boundedWriteConn struct {
	net.Conn
	mu      sync.Mutex
	set     int
	cleared int
}

func (c *boundedWriteConn) SetWriteDeadline(deadline time.Time) error {
	c.mu.Lock()
	if deadline.IsZero() {
		c.cleared++
	} else {
		c.set++
		deadline = time.Now().Add(250 * time.Millisecond)
	}
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(deadline)
}

// TestPeerWriteDeadline bounds a blocked network writer and clears the
// deadline after both timed-out and successful writes.
func TestPeerWriteDeadline(t *testing.T) {
	for _, test := range []struct {
		name     string
		readable bool
	}{
		{name: "blocked"},
		{name: "readable", readable: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			local, remote := net.Pipe()
			defer local.Close()
			defer remote.Close()
			conn := &boundedWriteConn{Conn: local}
			p := &Peer{
				conn:            conn,
				cfg:             Config{ChainParams: &chaincfg.RegressionNetParams},
				protocolVersion: wire.ProtocolVersion,
			}
			if test.readable {
				go func() {
					_, _ = io.Copy(io.Discard, remote)
				}()
			}
			done := make(chan error, 1)
			go func() {
				done <- p.writeMessage(wire.NewMsgPing(1),
					wire.LatestEncoding)
			}()
			select {
			case err := <-done:
				if test.readable {
					require.NoError(t, err)
				} else {
					var netErr net.Error
					require.ErrorAs(t, err, &netErr)
					require.True(t, netErr.Timeout())
				}
			case <-time.After(2 * time.Second):
				_ = remote.Close()
				<-done
				t.Fatal("peer write did not finish before the deadline")
			}
			conn.mu.Lock()
			defer conn.mu.Unlock()
			require.Equal(t, 1, conn.set)
			require.Equal(t, 1, conn.cleared)
		})
	}
}
