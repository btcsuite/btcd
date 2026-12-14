package main

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/connmgr"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/internal/inbound"
	"github.com/btcsuite/btcd/internal/socks"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/netsync"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	// logRotator must be non-nil or any log write (e.g. from
	// OnVerAck's double-call guard) panics via logWriter.Write.
	initLogRotator(filepath.Join(os.TempDir(), "btcd-server-test.log"))

	// Also send what the RPC server logs to testRPCLog for the websocket
	// tests. This must happen before any test runs: server goroutines read
	// rpcsLog without synchronization, even after their client shut down.
	rpcsLog = btclog.NewBackend(
		io.MultiWriter(logWriter{}, testRPCLog),
	).Logger("RPCS")

	os.Exit(m.Run())
}

// newTestServerPeer creates a minimal serverPeer suitable for unit
// tests that exercise the peer lifecycle logic without starting the
// full server.  The returned server's peerLifecycle channel is
// buffered so the handler never blocks during tests.
func newTestServerPeer(t *testing.T) (*server, *serverPeer) {
	t.Helper()

	s := &server{
		peerLifecycle: make(chan peerLifecycleEvent, 10),
	}
	sp := newServerPeer(s, false)
	sp.Peer = peer.NewInboundPeer(&peer.Config{
		ChainParams: &chaincfg.SimNetParams,
	})

	return s, sp
}

// recvLifecycleEvent reads a single event from the peerLifecycle
// channel or fails the test after a timeout.
func recvLifecycleEvent(
	t *testing.T, ch <-chan peerLifecycleEvent,
) peerLifecycleEvent {

	t.Helper()

	select {
	case ev := <-ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peerLifecycleEvent")
		return peerLifecycleEvent{}
	}
}

// TestOnVerAckDoubleCall verifies that calling OnVerAck twice on
// the same serverPeer does not panic. The double-call guard must
// log an error and leave verAckCh closed.
func TestOnVerAckDoubleCall(t *testing.T) {
	t.Parallel()

	_, sp := newTestServerPeer(t)
	var releases atomic.Uint32
	sp.releaseInboundHandshake = func() {
		releases.Add(1)
	}

	sp.OnVerAck(nil, nil)

	select {
	case <-sp.verAckCh:
	default:
		t.Fatal("verAckCh should be closed after first OnVerAck call")
	}

	require.NotPanics(t, func() {
		sp.OnVerAck(nil, nil)
	})

	select {
	case <-sp.verAckCh:
	default:
		t.Fatal("verAckCh should still be closed after second OnVerAck call")
	}
	require.Equal(t, uint32(1), releases.Load(),
		"the source-prefix slot must be released exactly once")
}

// TestHandshakeReleaseOnDisconnect verifies that a connection which
// disconnects before verack releases its source-prefix slot.
func TestHandshakeReleaseOnDisconnect(t *testing.T) {
	t.Parallel()

	s, sp := newTestServerPeer(t)
	var releases atomic.Uint32
	sp.releaseInboundHandshake = func() {
		releases.Add(1)
	}

	sp.Disconnect()
	go s.peerLifecycleHandler(sp)

	event := recvLifecycleEvent(t, s.peerLifecycle)
	require.Equal(t, peerDone, event.action)
	require.Equal(t, uint32(1), releases.Load())
}

// TestInboundPeerReservation verifies that listener capacity is derived from
// the configured peer mode while connmgr retains its automatic target.
func TestInboundPeerReservation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		maxPeers       int
		permanentPeers int
		automatic      bool
		wantTarget     int
		wantReserved   int
		wantInbound    uint32
	}{
		{
			name: "connect only", maxPeers: 8,
			permanentPeers: 1, wantReserved: 1, wantInbound: 7,
		},
		{
			name: "connect only capped", maxPeers: 8,
			permanentPeers: 10,
			wantReserved:   8, wantInbound: 0,
		},
		{
			name: "simnet without peers", maxPeers: 8, wantReserved: 0,
			wantInbound: 8,
		},
		{
			name: "simnet with peers", maxPeers: 8, permanentPeers: 3,
			wantReserved: 3, wantInbound: 5,
		},
		{
			name: "automatic without add peers", maxPeers: 125,
			automatic: true, wantTarget: 8,
			wantReserved: 8, wantInbound: 117,
		},
		{
			name: "add peers below target", maxPeers: 125,
			permanentPeers: 3, automatic: true, wantTarget: 8,
			wantReserved: 11, wantInbound: 114,
		},
		{
			name: "add peers above target", maxPeers: 10,
			permanentPeers: 9, automatic: true, wantTarget: 1,
			wantReserved: 10, wantInbound: 0,
		},
		{
			name: "add peers at max peers", maxPeers: 10,
			permanentPeers: 10, automatic: true,
			wantReserved: 10, wantInbound: 0,
		},
		{
			name: "add peers above max peers", maxPeers: 10,
			permanentPeers: 12, automatic: true,
			wantReserved: 10, wantInbound: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			targetOutbound := targetOutboundPeers(
				test.maxPeers, test.permanentPeers,
				test.automatic,
			)
			require.Equal(t, test.wantTarget, targetOutbound)

			reserved := reservedOutboundPeers(
				test.maxPeers, targetOutbound,
				test.permanentPeers, test.automatic,
			)
			require.Equal(t, test.wantReserved, reserved)
			require.Equal(t, test.wantInbound, maxInboundPeers(
				test.maxPeers, reserved,
			))
		})
	}
}

// TestIsWhitelistedProxiedAddr checks that a peer reached through a proxy is
// whitelisted by its own address rather than the proxy's, so whitelisting a
// local Tor proxy's address doesn't whitelist every peer reached through it.
// Connections made through the proxy report the peer as their remote address,
// which is what outboundPeerConnected passes to isWhitelisted.
func TestIsWhitelistedProxiedAddr(t *testing.T) {
	originalCfg := cfg
	t.Cleanup(func() {
		cfg = originalCfg
	})

	_, loopback, err := net.ParseCIDR("127.0.0.0/8")
	require.NoError(t, err)
	_, peers, err := net.ParseCIDR("192.0.2.0/24")
	require.NoError(t, err)

	addr := &socks.ProxiedAddr{Net: "tcp", Host: "192.0.2.1", Port: 8333}

	cfg = &config{whitelists: []*net.IPNet{loopback}}
	require.False(t, isWhitelisted(addr))

	cfg = &config{whitelists: []*net.IPNet{peers}}
	require.True(t, isWhitelisted(addr))
}

// TestInboundPeerAdmissionSourceLimits verifies that loopback and whitelisted
// peers retain the ordinary pending-handshake and V2 source limits.
func TestInboundPeerAdmissionSourceLimits(t *testing.T) {
	_, whitelist, err := net.ParseCIDR("192.0.2.0/24")
	require.NoError(t, err)

	originalCfg := cfg
	t.Cleanup(func() {
		cfg = originalCfg
	})

	tests := []struct {
		name            string
		addr            net.Addr
		whitelists      []*net.IPNet
		wantWhitelisted bool
	}{
		{
			name: "loopback",
			addr: &net.TCPAddr{
				IP: net.ParseIP("127.0.0.2"), Port: 8333,
			},
		},
		{
			name: "whitelisted",
			addr: &net.TCPAddr{
				IP: net.ParseIP("192.0.2.1"), Port: 8333,
			},
			whitelists:      []*net.IPNet{whitelist},
			wantWhitelisted: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg = &config{whitelists: test.whitelists}
			s := &server{inboundAdmission: inbound.New()}

			var releases []func()
			for i := 0; i < 20; i++ {
				whitelisted, release, _, err :=
					s.acquireInboundPeerAdmission(test.addr)
				if err != nil {
					break
				}

				require.Equal(
					t, test.wantWhitelisted, whitelisted,
				)
				releases = append(releases, release)
			}
			require.Less(t, len(releases), 20,
				"the source pending limit must reject a peer")
			for _, release := range releases {
				release()
			}

			var v2Rejections int
			for i := 0; i < 20; i++ {
				whitelisted, releaseSource, v2Admission, err :=
					s.acquireInboundPeerAdmission(test.addr)
				require.NoError(t, err)
				require.Equal(
					t, test.wantWhitelisted, whitelisted,
				)
				releaseSource()

				releaseV2, err := v2Admission.Acquire()
				if err != nil {
					v2Rejections++
					break
				}
				releaseV2()

				releaseV2, err = v2Admission.Acquire()
				require.NoError(t, err,
					"the second CPU phase must not consume "+
						"another rate token")
				releaseV2()
			}
			require.Equal(t, 1, v2Rejections,
				"the V2 source rate must reject a peer")
		})
	}
}

// TestPeerLifecycleOrdering verifies that when verack arrives before
// disconnect, peerLifecycleHandler emits peerAdd followed by peerDone
// on the peerLifecycle channel -- never out of order.
func TestPeerLifecycleOrdering(t *testing.T) {
	t.Parallel()

	s, sp := newTestServerPeer(t)

	// Simulate verack received before the handler starts.
	close(sp.verAckCh)

	go s.peerLifecycleHandler(sp)

	first := recvLifecycleEvent(t, s.peerLifecycle)
	require.Equal(t, peerAdd, first.action,
		"first lifecycle event must be peerAdd")
	require.Equal(t, sp, first.sp)

	// Trigger disconnect after peerAdd is observed.
	sp.Disconnect()

	second := recvLifecycleEvent(t, s.peerLifecycle)
	require.Equal(t, peerDone, second.action,
		"second lifecycle event must be peerDone")
	require.Equal(t, sp, second.sp)
}

// TestPeerLifecycleSimultaneousReady verifies that when both verAckCh
// and Peer.Done() are ready before the handler runs, the system stays
// stable: peerDone is always emitted, and if peerAdd is emitted it
// precedes peerDone. Go's select is nondeterministic so peerAdd may
// be skipped -- both outcomes are valid per documented behavior.
func TestPeerLifecycleSimultaneousReady(t *testing.T) {
	t.Parallel()

	const iterations = 100
	var addEmitted int

	for i := 0; i < iterations; i++ {
		s, sp := newTestServerPeer(t)

		close(sp.verAckCh)
		sp.Disconnect()

		go s.peerLifecycleHandler(sp)

		first := recvLifecycleEvent(t, s.peerLifecycle)
		if first.action == peerAdd {
			addEmitted++
			second := recvLifecycleEvent(t, s.peerLifecycle)
			assert.Equal(t, peerDone, second.action,
				"iteration %d: peerAdd must be "+
					"followed by peerDone", i)
		} else {
			assert.Equal(t, peerDone, first.action,
				"iteration %d: sole event must "+
					"be peerDone", i)
		}
	}

	t.Logf("peerAdd emitted in %d/%d iterations "+
		"(both outcomes are valid per documented behavior)",
		addEmitted, iterations)
}

// TestServerSyncManagerCircularWait verifies that peerHandler does not deadlock
// with SyncManager when SyncManager's message channel is full/paused while
// RelayInventory is sending to a full relayInv channel, and that ordered
// NewPeer/DonePeer delivery still reaches SyncManager once unblocked.
func TestServerSyncManagerCircularWait(t *testing.T) {
	originalCfg := cfg
	cfg = &config{
		DisableDNSSeed: true,
		DisableListen:  false,
		SimNet:         false,
		MaxPeers:       2,
	}
	t.Cleanup(func() {
		cfg = originalCfg
	})

	params := chaincfg.SimNetParams
	genesisBlock := *params.GenesisBlock
	genesisBlock.Header.Timestamp = time.Now().Truncate(time.Second)
	for {
		hash := genesisBlock.BlockHash()
		if blockchain.HashToBig(&hash).Cmp(params.PowLimit) <= 0 {
			params.GenesisBlock = &genesisBlock
			params.GenesisHash = &hash
			break
		}
		genesisBlock.Header.Nonce++
	}

	dbPath := filepath.Join(t.TempDir(), "blocks")
	db, err := database.Create("ffldb", dbPath, params.Net)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
	})

	chain, err := blockchain.New(&blockchain.Config{
		DB:          db,
		ChainParams: &params,
		TimeSource:  blockchain.NewMedianTime(),
	})
	require.NoError(t, err)

	txMemPool := mempool.New(&mempool.Config{
		ChainParams: &params,
		BestHeight: func() int32 {
			return chain.BestSnapshot().Height
		},
	})

	cmgr, err := connmgr.New(&connmgr.Config{
		Dial: func(net.Addr) (net.Conn, error) {
			return nil, errors.New("dial disabled")
		},
	})
	require.NoError(t, err)

	s := &server{
		chainParams:          &params,
		addrManager:          addrmgr.New(t.TempDir(), nil),
		connManager:          cmgr,
		chain:                chain,
		txMemPool:            txMemPool,
		peerLifecycle:        make(chan peerLifecycleEvent, 8),
		syncPeers:            newSyncPeerQueue(),
		banPeers:             make(chan *serverPeer, 2),
		query:                make(chan interface{}),
		relayInv:             make(chan relayMsg, cfg.MaxPeers),
		broadcast:            make(chan broadcastMsg, 2),
		peerHeightsUpdate:    make(chan updatePeerHeightsMsg),
		modifyRebroadcastInv: make(chan interface{}),
		quit:                 make(chan struct{}),
	}

	s.syncManager, err = netsync.New(&netsync.Config{
		PeerNotifier: s,
		Chain:        chain,
		TxMemPool:    txMemPool,
		ChainParams:  &params,
		MaxPeers:     cfg.MaxPeers,
	})
	require.NoError(t, err)

	s.wg.Add(1)
	go s.peerHandler()
	t.Cleanup(func() {
		select {
		case <-s.quit:
		default:
			close(s.quit)
		}
		s.WaitForShutdown()
	})

	// Connect an outbound serverPeer advertising height 10 so SyncManager
	// selects it as syncPeer once NewPeer is delivered.
	verAckCh := make(chan struct{}, 2)
	sp := newServerPeer(s, false)
	sp.connReq = &connmgr.ConnReq{}
	sp.Peer, err = peer.NewOutboundPeer(&peer.Config{
		ChainParams:    &params,
		AllowSelfConns: true,
		Services:       wire.SFNodeNetwork,
		Listeners: peer.MessageListeners{
			OnVerAck: func(*peer.Peer, *wire.MsgVerAck) {
				verAckCh <- struct{}{}
			},
		},
	}, "127.0.0.1:18555")
	require.NoError(t, err)

	remotePeer := peer.NewInboundPeer(&peer.Config{
		ChainParams:    &params,
		AllowSelfConns: true,
		Services:       wire.SFNodeNetwork,
		NewestBlock: func() (*chainhash.Hash, int32, error) {
			return params.GenesisHash, 10, nil
		},
		Listeners: peer.MessageListeners{
			OnVerAck: func(*peer.Peer, *wire.MsgVerAck) {
				verAckCh <- struct{}{}
			},
		},
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = ln.Close()
	})

	acceptErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		remotePeer.AssociateConnection(conn)
		acceptErr <- nil
	}()

	dialConn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	sp.AssociateConnection(dialConn)
	require.NoError(t, <-acceptErr)

	t.Cleanup(func() {
		sp.Disconnect()
		remotePeer.Disconnect()
		sp.WaitForDisconnect()
		remotePeer.WaitForDisconnect()
	})

	for i := 0; i < 2; i++ {
		select {
		case <-verAckCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for verack")
		}
	}

	// Pause SyncManager and fill its msgChan (capacity MaxPeers*3 = 6) so
	// any synchronous NewPeer/IsCurrent call from peerHandler would block.
	unpause := s.syncManager.Pause()
	unpaused := false
	defer func() {
		if !unpaused {
			close(unpause)
		}
	}()

	dummyInv := wire.NewMsgInv()
	require.NoError(t, dummyInv.AddInvVect(
		wire.NewInvVect(wire.InvTypeBlock, params.GenesisHash),
	))
	for i := 0; i < cfg.MaxPeers*3; i++ {
		s.syncManager.QueueInv(dummyInv, sp.Peer)
	}

	// Trigger handleAddPeerMsg on peerHandler while SyncManager is blocked,
	// and simultaneously overflow s.relayInv (capacity MaxPeers = 2).
	sp.peerAdded.Store(true)
	s.peerLifecycle <- peerLifecycleEvent{action: peerAdd, sp: sp}

	relayDone := make(chan struct{})
	go func() {
		for i := 0; i < cfg.MaxPeers+2; i++ {
			iv := wire.NewInvVect(
				wire.InvTypeBlock, params.GenesisHash,
			)
			s.RelayInventory(iv, params.GenesisBlock.Header)
		}
		close(relayDone)
	}()

	select {
	case <-relayDone:
	case <-time.After(2 * time.Second):
		t.Fatal("peerHandler deadlocked while SyncManager was paused")
	}
	require.Equal(t, int32(1), s.ConnectedCount())

	// Positive control: resume SyncManager and verify NewPeer is delivered.
	close(unpause)
	unpaused = true

	require.Eventually(t, func() bool {
		return s.syncManager.SyncPeerID() == sp.ID()
	}, 2*time.Second, 10*time.Millisecond)

	// Disconnect peer and verify DonePeer clears syncPeer in order.
	sp.Disconnect()
	s.peerLifecycle <- peerLifecycleEvent{action: peerDone, sp: sp}

	require.Eventually(t, func() bool {
		return s.syncManager.SyncPeerID() == 0 &&
			s.ConnectedCount() == 0
	}, 2*time.Second, 10*time.Millisecond)

	close(s.quit)
	shutDone := make(chan struct{})
	go func() {
		s.WaitForShutdown()
		close(shutDone)
	}()
	select {
	case <-shutDone:
	case <-time.After(2 * time.Second):
		t.Fatal("server shutdown timed out")
	}
}
