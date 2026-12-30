//go:build rpctest
// +build rpctest

package integration

import (
	"fmt"
	"math/rand"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

const (
	syncRaceIterations           = 1000
	syncRaceConcurrency          = 300
	syncRaceHandshakeConcurrency = 8
	syncRaceRegistrationWait     = 15 * time.Second
	syncRaceRunDuration          = 90 * time.Second
	syncRaceProofBlocks          = 5
	syncRaceProofWait            = 8 * time.Second
)

// fakePeerConn connects to the node at nodeAddr, performs the
// minimum version/verack handshake so the node registers a peer
// (NewPeer) and then disconnects so the node runs DonePeer. This
// simulates attacker traffic: many connections that complete the
// handshake then drop, stressing the sync manager's ordering of
// NewPeer/DonePeer.
func fakePeerConn(
	nodeAddr string, sourceIndex int, handshakeSlots chan struct{},
	ready chan<- struct{}, disconnect <-chan struct{},
) error {

	select {
	case <-disconnect:
		return nil
	default:
	}

	select {
	case handshakeSlots <- struct{}{}:
	case <-disconnect:
		return nil
	}
	handshakeSlotHeld := true
	defer func() {
		if handshakeSlotHeld {
			<-handshakeSlots
		}
	}()

	select {
	case <-disconnect:
		return nil
	default:
	}

	// Assign each worker a separate loopback /24 so this lifecycle test
	// remains independent from per-source peer policy.
	sourceIP := net.IPv4(
		127, byte(sourceIndex/256+1), byte(sourceIndex%256), 1,
	)
	dialer := net.Dialer{
		Timeout:   5 * time.Second,
		LocalAddr: &net.TCPAddr{IP: sourceIP},
	}
	conn, err := dialer.Dial("tcp", nodeAddr)
	if err != nil {
		return err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	nodeTCP, err := net.ResolveTCPAddr("tcp", nodeAddr)
	if err != nil {
		return err
	}
	you := wire.NewNetAddress(
		nodeTCP, wire.SFNodeNetwork|wire.SFNodeWitness,
	)
	me := wire.NewNetAddress(
		&net.TCPAddr{IP: sourceIP, Port: 0},
		wire.SFNodeNetwork|wire.SFNodeWitness,
	)
	you.Timestamp = time.Time{}
	me.Timestamp = time.Time{}

	nonce := uint64(rand.Int63())
	msgVersion := wire.NewMsgVersion(me, you, nonce, 0)
	msgVersion.Services = wire.SFNodeNetwork | wire.SFNodeWitness

	err = wire.WriteMessage(
		conn, msgVersion, wire.ProtocolVersion, wire.SimNet,
	)
	if err != nil {
		return err
	}

	var pingNonce uint64
	var awaitingPong bool
	for {
		msg, _, err := wire.ReadMessage(conn, wire.ProtocolVersion, wire.SimNet)
		if err != nil {
			return err
		}
		switch msg := msg.(type) {
		case *wire.MsgVersion:
			// Node's version; send verack.
			err := wire.WriteMessage(
				conn, wire.NewMsgVerAck(),
				wire.ProtocolVersion, wire.SimNet,
			)
			if err != nil {
				return err
			}

		case *wire.MsgSendAddrV2:
			// Optional; keep reading.

		case *wire.MsgVerAck:
			// A pong proves the server processed our verack and
			// released its incomplete-handshake source slot.
			pingNonce = uint64(rand.Int63())
			awaitingPong = true
			err := wire.WriteMessage(
				conn, wire.NewMsgPing(pingNonce),
				wire.ProtocolVersion, wire.SimNet,
			)
			if err != nil {
				return err
			}

		case *wire.MsgPong:
			if !awaitingPong || msg.Nonce != pingNonce {
				continue
			}

			// Keep the registered peer open until all peers are
			// ready to disconnect together.
			<-handshakeSlots
			handshakeSlotHeld = false
			ready <- struct{}{}
			<-disconnect

			return nil

		default:
			// Ignore other messages (e.g. wtxidrelay) and keep reading.
		}
	}
}

// waitForConnectionCount waits for the server's registered peer count to
// reach the expected value.
func waitForConnectionCount(
	getConnectionCount func() rpcclient.FutureGetConnectionCountResult,
	want int64,
) error {

	deadline := time.NewTimer(syncRaceRegistrationWait)
	defer deadline.Stop()

	var got int64 = -1
	for {
		future := getConnectionCount()
		select {
		case response := <-future:
			// Put the response back into the buffered future so its
			// public Receive method retains the standard decoding and
			// error handling.
			future <- response

			var err error
			got, err = future.Receive()
			if err != nil {
				return err
			}

		case <-deadline.C:
			return fmt.Errorf(
				"timed out waiting for %d registered peers, "+
					"last count %d", want, got,
			)
		}

		if got == want {
			return nil
		}

		poll := time.NewTimer(10 * time.Millisecond)
		select {
		case <-poll.C:

		case <-deadline.C:
			if !poll.Stop() {
				<-poll.C
			}
			return fmt.Errorf(
				"timed out waiting for %d registered peers, "+
					"last count %d", want, got,
			)
		}
	}
}

// runFakePeerBatch registers one full wave of peers, disconnects them
// together, and waits for every worker and server-side peer removal.
func runFakePeerBatch(
	nodeAddr string,
	getConnectionCount func() rpcclient.FutureGetConnectionCountResult,
) error {

	handshakeSlots := make(
		chan struct{}, syncRaceHandshakeConcurrency,
	)
	ready := make(chan struct{}, syncRaceConcurrency)
	disconnect := make(chan struct{})
	errCh := make(chan error, syncRaceConcurrency)

	var disconnectOnce sync.Once
	disconnectAll := func() {
		disconnectOnce.Do(func() {
			close(disconnect)
		})
	}
	defer disconnectAll()

	for i := 0; i < syncRaceConcurrency; i++ {
		go func(sourceIndex int) {
			errCh <- fakePeerConn(
				nodeAddr, sourceIndex, handshakeSlots, ready,
				disconnect,
			)
		}(i)
	}

	var firstErr error
	var results int
	for readyPeers := 0; readyPeers < syncRaceConcurrency &&
		firstErr == nil; {

		select {
		case <-ready:
			readyPeers++

		case err := <-errCh:
			results++
			if err == nil {
				firstErr = fmt.Errorf(
					"fake peer exited before disconnect barrier",
				)
				break
			}

			firstErr = fmt.Errorf(
				"fake peer failed before disconnect barrier: %w",
				err,
			)
		}
	}

	if firstErr == nil {
		err := waitForConnectionCount(
			getConnectionCount, syncRaceConcurrency,
		)
		if err != nil {
			firstErr = fmt.Errorf(
				"peer registration barrier: %w", err,
			)
		}
	}

	disconnectAll()
	for results < syncRaceConcurrency {
		err := <-errCh
		results++
		if firstErr == nil && err != nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}

	err := waitForConnectionCount(getConnectionCount, 0)
	if err != nil {
		return fmt.Errorf("peer removal barrier: %w", err)
	}

	return nil
}

// TestSyncManagerRaceCorruption stresses a single simnet node with many inbound
// connections that complete the version/verack handshake then disconnect. It
// verifies that the stressed node can receive blocks from a fresh live peer.
func TestSyncManagerRaceCorruption(t *testing.T) {
	// This test deliberately opens more concurrent peers than the default
	// inbound limit. Raise the harness limit so admission does not dilute the
	// sync-manager lifecycle stress this test is intended to apply.
	stressedHarness, err := rpctest.New(
		&chaincfg.SimNetParams, nil, []string{"--maxpeers=400"}, "",
	)
	require.NoError(t, err)
	require.NoError(t, stressedHarness.SetUp(true, 0))
	t.Cleanup(func() {
		require.NoError(t, stressedHarness.TearDown())
	})

	nodeAddr := stressedHarness.P2PAddress()
	deadline := time.Now().Add(syncRaceRunDuration)
	iter := 0
	var done int

	for time.Now().Before(deadline) && iter < syncRaceIterations {
		err := runFakePeerBatch(
			nodeAddr, stressedHarness.Client.GetConnectionCountAsync,
		)
		require.NoError(t, err)

		done += syncRaceConcurrency
		iter += syncRaceConcurrency
	}

	// Connect a live node and verify that the stressed node receives its blocks.
	newHarness, err := rpctest.New(&chaincfg.SimNetParams, nil, nil, "")
	require.NoError(t, err)
	require.NoError(t, newHarness.SetUp(true, 0))
	defer func() { _ = newHarness.TearDown() }()
	defer func() {
		if !t.Failed() {
			return
		}
		for name, harness := range map[string]*rpctest.Harness{
			"stressed":  stressedHarness,
			"generator": newHarness,
		} {
			hash, height, blockErr := harness.Client.GetBestBlock()
			peers, peerErr := harness.Client.GetPeerInfo()
			chain, chainErr := harness.Client.GetBlockChainInfo()
			t.Logf("%s: best=%v height=%d blockErr=%v "+
				"peers=%+v peerErr=%v chain=%+v chainErr=%v",
				name, hash, height, blockErr, peers, peerErr,
				chain, chainErr)
		}
	}()

	require.NoError(t, rpctest.ConnectNode(stressedHarness, newHarness),
		"stressed node must connect to the new node")

	// ConnectNode waits for registration only on the stressed node. Wait for
	// the generator to register its inbound peer before mining, so its initial
	// block announcements have a registered recipient.
	require.NoError(t, waitForConnectionCount(
		newHarness.Client.GetConnectionCountAsync, 1,
	))
	for _, harness := range []*rpctest.Harness{stressedHarness, newHarness} {
		peers, err := harness.Client.GetPeerInfo()
		require.NoError(t, err)
		require.Len(t, peers, 1)
	}

	_, heightBefore, err := stressedHarness.Client.GetBestBlock()
	require.NoError(t, err)

	_, err = newHarness.Client.Generate(syncRaceProofBlocks)
	require.NoError(t, err)

	time.Sleep(syncRaceProofWait)

	_, heightAfter, err := stressedHarness.Client.GetBestBlock()
	require.NoError(t, err)

	expected := heightBefore + int32(syncRaceProofBlocks)
	require.GreaterOrEqualf(t, heightAfter, expected,
		"block propagation failed after %d fake "+
			"peer cycles (height %d -> %d)",
		done, heightBefore, heightAfter)

	t.Logf("completed %d fake peer cycles; "+
		"node synced (height %d -> %d)",
		done, heightBefore, heightAfter)
}

// dialPreVerackPeer connects to nodeAddr and exchanges version messages without
// sending verack. The caller is responsible for closing the returned
// connection.
func dialPreVerackPeer(nodeAddr string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", nodeAddr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	connected := false
	defer func() {
		if !connected {
			_ = conn.Close()
		}
	}()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	nodeTCP, err := net.ResolveTCPAddr("tcp", nodeAddr)
	if err != nil {
		return nil, err
	}

	you := wire.NewNetAddress(
		nodeTCP, wire.SFNodeNetwork|wire.SFNodeWitness,
	)
	me := wire.NewNetAddress(
		&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0},
		wire.SFNodeNetwork|wire.SFNodeWitness,
	)
	you.Timestamp = time.Time{}
	me.Timestamp = time.Time{}

	nonce := uint64(rand.Int63())
	msgVersion := wire.NewMsgVersion(me, you, nonce, 0)
	msgVersion.Services = wire.SFNodeNetwork | wire.SFNodeWitness

	err = wire.WriteMessage(
		conn, msgVersion, wire.ProtocolVersion, wire.SimNet,
	)
	if err != nil {
		return nil, err
	}

	msg, _, err := wire.ReadMessage(
		conn, wire.ProtocolVersion, wire.SimNet,
	)
	if err != nil {
		return nil, err
	}
	if _, ok := msg.(*wire.MsgVersion); !ok {
		return nil, fmt.Errorf("expected version message, got %T", msg)
	}

	connected = true
	return conn, nil
}

// TestPreVerackDisconnect verifies that a peer disconnecting
// before completing the version/verack handshake does not corrupt
// the sync manager state. In this case only a peerDone event is
// produced (no peerAdd), since peerLifecycleHandler only sends
// peerAdd when verAckCh is closed. The node must remain healthy.
func TestPreVerackDisconnect(t *testing.T) {
	harness, err := rpctest.New(&chaincfg.SimNetParams, nil, nil, "")
	require.NoError(t, err)
	require.NoError(t, harness.SetUp(true, 0))
	t.Cleanup(func() { _ = harness.TearDown() })

	nodeAddr := harness.P2PAddress()

	// Connect and exchange version messages, then disconnect without sending
	// verack. This is expected to produce a peerDone without a preceding
	// peerAdd in the lifecycle channel.
	const (
		preVerackAttempts     = 50
		preVerackRetryTimeout = 5 * time.Second
		preVerackRetryDelay   = 10 * time.Millisecond
	)

	retries := 0
	for i := 0; i < preVerackAttempts; i++ {
		deadline := time.Now().Add(preVerackRetryTimeout)
		for {
			conn, err := dialPreVerackPeer(nodeAddr)
			if err == nil {
				require.NoError(t, conn.Close())
				break
			}

			if time.Now().After(deadline) {
				t.Fatalf("pre-verack attempt %d did not complete: %v",
					i+1, err)
			}

			retries++
			time.Sleep(preVerackRetryDelay)
		}
	}
	t.Logf("completed %d pre-verack disconnects with %d retries",
		preVerackAttempts, retries)

	// Allow the node time to process all the disconnects.
	time.Sleep(2 * time.Second)

	// Verify the node is still healthy: connect a real peer, generate
	// blocks, and confirm the harness syncs them.
	helper, err := rpctest.New(&chaincfg.SimNetParams, nil, nil, "")
	require.NoError(t, err)
	require.NoError(t, helper.SetUp(true, 0))
	defer func() { _ = helper.TearDown() }()

	require.NoError(t, rpctest.ConnectNode(harness, helper))

	// ConnectNode waits for registration only on the dialing node. Wait for
	// the helper too, so its block announcements have a recipient.
	require.NoError(t, waitForConnectionCount(
		helper.Client.GetConnectionCountAsync, 1,
	))

	_, heightBefore, err := harness.Client.GetBestBlock()
	require.NoError(t, err)

	_, err = helper.Client.Generate(3)
	require.NoError(t, err)

	time.Sleep(5 * time.Second)

	_, heightAfter, err := harness.Client.GetBestBlock()
	require.NoError(t, err)

	require.GreaterOrEqual(t, heightAfter, heightBefore+3,
		"node failed to sync after pre-verack disconnects")

	t.Logf("node healthy after %d pre-verack disconnects "+
		"(height %d -> %d)",
		preVerackAttempts, heightBefore, heightAfter)
}
