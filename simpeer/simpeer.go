// Package simpeer provides a simulated-peer helper for tests: two real
// peer.Peer instances wired together over an in-memory connection, so any
// package can inject and observe wire messages without opening sockets.
//
// The supported faults are:
//
//	connection faults
//	  FailConnect   Options.FailConnect -> New returns ErrConnectFailed
//	  drop-midway   Drop() closes the wire abruptly mid-session
//	  slow          DelayNext(d) holds the next Send for d
//	message faults
//	  empty         caller sends a message with no content (e.g. empty inv)
//	  drop          DropNext() silently discards the next Send
//	  duplicate     DuplicateNext() delivers the next Send twice
//	  malformed     MalformedNext() corrupts the next frame's checksum
//	  lie           caller sends a crafted false-content message
//	timing faults
//	  never-reply   Mute() swallows everything Remote writes
//	  out-of-order  SendOutOfOrder(first, second) swaps delivery order
//	  delayed       DelayNext(d) delays the next message
package simpeer

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
)

// handshakeTimeout bounds the version/verack exchange inside New.
const handshakeTimeout = 5 * time.Second

var (
	// ErrConnectFailed is returned by New when the connect-fail fault
	// (Options.FailConnect) is armed.
	ErrConnectFailed = errors.New("simpeer: connect failed (injected fault)")

	// ErrNotConnected is returned by Send / SendOutOfOrder when the Remote
	// peer is not connected (e.g. after Drop).
	ErrNotConnected = errors.New("simpeer: remote not connected")
)

// Options configures New. A nil *Options selects all defaults.
type Options struct {
	// LocalConfig is merged over the helper's defaults: non-zero fields
	// win, listeners are taken wholesale and the helper chains its own
	// observers onto them (the caller's callbacks are never swallowed).
	// Use it to attach MessageListeners for the LOCAL peer.
	LocalConfig *peer.Config

	// FailConnect arms the connect-fail fault: New returns ErrConnectFailed
	// immediately and starts no goroutines.
	FailConnect bool
}

// armedFaults are the one-shot faults consumed by the next Send.
type armedFaults struct {
	duplicate bool
	drop      bool
	malformed bool
	delay     time.Duration
}

// Pair is a connected, handshake-complete pair of real peer.Peer
// instances over an in-memory connection.
type Pair struct {
	// Local is our node's peer: attach listeners via Options.LocalConfig
	// and assert on its state.
	Local *peer.Peer

	// Remote plays the far side of the conversation; Send injects
	// messages through it. See DuplicateNext and friends for faults.
	Remote *peer.Peer

	// Sent receives every message Local SENDS, in order — a tee of the
	// OnWrite callback, including handshake chatter (version, verack),
	// so drain until the message type you care about.
	Sent chan wire.Message

	localEnd, remoteEnd *memConn
	closeOnce           sync.Once

	// protoVersion and netMagic encode raw frames for the malformed fault.
	protoVersion uint32
	netMagic     wire.BitcoinNet

	// faults holds the one-shot faults armed for the next Send.
	faultMu sync.Mutex
	faults  armedFaults
}

// New creates the pair, connects both peers over an in-memory connection
// and completes the version/verack handshake before returning. nil opts =
// all defaults.
func New(opts *Options) (*Pair, error) {
	if opts == nil {
		opts = &Options{}
	}
	if opts.FailConnect {
		return nil, ErrConnectFailed
	}

	// Buffered: the local peer's write loop must never block on a test
	// that isn't reading (256 >> any conversation in these tests).
	sent := make(chan wire.Message, 256)
	veracks := make(chan struct{}, 2)

	// Local config: defaults first, then the caller's overrides.
	localCfg := defaultCfg()
	if opts.LocalConfig != nil {
		// Copy: never mutate the caller's struct.
		user := *opts.LocalConfig
		if user.ChainParams != nil {
			localCfg.ChainParams = user.ChainParams
		}
		if user.ProtocolVersion != 0 {
			localCfg.ProtocolVersion = user.ProtocolVersion
		}
		if user.NewestBlock != nil {
			localCfg.NewestBlock = user.NewestBlock
		}
		localCfg.Listeners = user.Listeners
	}

	// Chain our OnWrite tee onto the (possibly caller-provided) one.
	userOnWrite := localCfg.Listeners.OnWrite
	localCfg.Listeners.OnWrite = func(p *peer.Peer, n int, m wire.Message,
		err error) {

		sent <- m
		if userOnWrite != nil {
			userOnWrite(p, n, m, err)
		}
	}

	// Chain the handshake counter onto OnVerAck — both configs need it.
	userOnVerAck := localCfg.Listeners.OnVerAck
	localCfg.Listeners.OnVerAck = func(p *peer.Peer, msg *wire.MsgVerAck) {
		select {
		case veracks <- struct{}{}:
		default:
		}
		if userOnVerAck != nil {
			userOnVerAck(p, msg)
		}
	}

	remoteCfg := defaultCfg()
	remoteOnVerAck := remoteCfg.Listeners.OnVerAck
	remoteCfg.Listeners.OnVerAck = func(p *peer.Peer, msg *wire.MsgVerAck) {
		select {
		case veracks <- struct{}{}:
		default:
		}
		if remoteOnVerAck != nil {
			remoteOnVerAck(p, msg)
		}
	}

	// Local accepts (inbound), Remote dials us (outbound) — mirrors how
	// a real node experiences a peer connecting to it.
	local := peer.NewInboundPeer(localCfg)
	remote, err := peer.NewOutboundPeer(remoteCfg, "127.0.0.1:18333")
	if err != nil {
		return nil, fmt.Errorf("simpeer: NewOutboundPeer: %w", err)
	}

	localEnd, remoteEnd := newMemConns()

	// Associate the remote first: its version message then sits waiting
	// on the pipe for the local peer's read loop. AssociateConnection
	// never blocks — it attaches the conn and spawns background goroutines.
	remote.AssociateConnection(remoteEnd)
	local.AssociateConnection(localEnd)

	// Each side fires OnVerAck on RECEIPT of the peer's verack, so a
	// complete exchange yields exactly two signals.
	for i := 0; i < 2; i++ {
		select {
		case <-veracks:
		case <-time.After(handshakeTimeout):
			local.Disconnect()
			remote.Disconnect()
			return nil, fmt.Errorf(
				"simpeer: handshake timeout (%d/2 veracks)", i)
		}
	}

	return &Pair{
		Local:        local,
		Remote:       remote,
		Sent:         sent,
		localEnd:     localEnd,
		remoteEnd:    remoteEnd,
		protoVersion: local.ProtocolVersion(),
		netMagic:     localCfg.ChainParams.Net,
	}, nil
}

// DuplicateNext arms the duplicate fault for one message: the next Send
// delivers the message to Local twice, back to back, then disarms itself.
//
// One-shot on purpose: a failed assertion then blames exactly one injected
// duplicate instead of "every message was doubled while the switch was on".
//
// The duplicate happens at message level (not inside memConn.Write) because
// the wire encoder writes a message as two Write calls — header then payload
// — so duplicating raw bytes would corrupt the frame.
func (p *Pair) DuplicateNext() {
	p.faultMu.Lock()
	p.faults.duplicate = true
	p.faultMu.Unlock()
}

// DropNext arms the drop fault for one message: the next Send returns nil
// but nothing is delivered to Local.
func (p *Pair) DropNext() {
	p.faultMu.Lock()
	p.faults.drop = true
	p.faultMu.Unlock()
}

// DelayNext arms the delay fault for one message: the next Send holds the
// message for d before writing it (Send keeps its sync contract and simply
// returns d later).
func (p *Pair) DelayNext(d time.Duration) {
	p.faultMu.Lock()
	p.faults.delay = d
	p.faultMu.Unlock()
}

// MalformedNext arms the malformed fault for one message: the next Send
// encodes msg normally and corrupts the frame's checksum. Local's read loop
// rejects it and disconnects the peer.
func (p *Pair) MalformedNext() {
	p.faultMu.Lock()
	p.faults.malformed = true
	p.faultMu.Unlock()
}

// Send injects msg from the remote side into the local peer and blocks
// until the bytes have been written. Armed one-shot faults modify this
// delivery. If DuplicateNext is armed the message is delivered twice and
// Send waits for BOTH writes.
//
// Deadlock rule: never call Send from inside a MessageListeners callback —
// callbacks run on the local peer's read goroutine, and the injected
// message can only be consumed by that same goroutine.
func (p *Pair) Send(msg wire.Message) error {
	if p.Remote == nil || !p.Remote.Connected() {
		return ErrNotConnected
	}

	p.faultMu.Lock()
	f := p.faults
	p.faults = armedFaults{}
	p.faultMu.Unlock()

	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	if f.malformed {
		return p.injectMalformed(msg)
	}
	if f.drop {
		return nil
	}

	p.writeRemote(msg)
	if f.duplicate {
		p.writeRemote(msg)
	}

	return nil
}

// SendOutOfOrder injects two messages so that Local reads second before
// first. Both writes are complete before returning. Armed one-shot faults
// are not consulted.
func (p *Pair) SendOutOfOrder(first, second wire.Message) error {
	if p.Remote == nil || !p.Remote.Connected() {
		return ErrNotConnected
	}

	p.writeRemote(second)
	p.writeRemote(first)

	return nil
}

// Mute makes Remote stop delivering messages to Local: writes from the
// Remote side are swallowed silently ("never-reply" fault). Local can still
// write, so Remote receives Local's messages, but its replies never arrive.
// Reversible with Unmute.
func (p *Pair) Mute() { p.remoteEnd.setMuted(true) }

// Unmute reverses Mute.
func (p *Pair) Unmute() { p.remoteEnd.setMuted(false) }

// Drop simulates an abrupt connection drop mid-session: the wire is closed
// without peer.Disconnect saying goodbye. Both peers' read loops observe
// EOF and disconnect themselves.
func (p *Pair) Drop() error {
	return p.localEnd.Close()
}

// writeRemote queues msg through the Remote peer and waits until the bytes
// have been written.
//
// QueueMessage always signals done — after a successful write, on a write
// error, or during disconnect cleanup — so this wait can never hang forever.
func (p *Pair) writeRemote(msg wire.Message) {
	done := make(chan struct{})
	p.Remote.QueueMessage(msg, done)
	<-done
}

// injectMalformed writes a frame for msg with a corrupted checksum straight
// into Local's inbox.
func (p *Pair) injectMalformed(msg wire.Message) error {
	var buf bytes.Buffer
	_, err := wire.WriteMessageWithEncodingN(&buf, msg, p.protoVersion,
		p.netMagic, wire.LatestEncoding)
	if err != nil {
		return fmt.Errorf("simpeer: encode malformed frame: %w", err)
	}
	raw := buf.Bytes()
	if len(raw) == 0 {
		return errors.New("simpeer: empty frame")
	}
	raw[len(raw)-1] ^= 0xff

	_, err = p.remoteEnd.Write(raw)
	return err
}

// Close tears down both peers and both ends of the connection. Safe to call
// multiple times; leaves no goroutines behind.
func (p *Pair) Close() error {
	p.closeOnce.Do(func() {
		p.Local.Disconnect()
		p.Remote.Disconnect()
		_ = p.localEnd.Close()
		_ = p.remoteEnd.Close()
	})

	return nil
}

// defaultCfg returns the default peer config: a modern ProtocolVersion (the
// peer only answers pings above BIP0031), SimNet chain parameters, and
// AllowSelfConns because both ends are us.
func defaultCfg() *peer.Config {
	return &peer.Config{
		ChainParams:     &chaincfg.SimNetParams,
		ProtocolVersion: wire.ProtocolVersion,
		Services:        wire.SFNodeNetwork,
		AllowSelfConns:  true,
		NewestBlock: func() (*chainhash.Hash, int32, error) {
			return &chainhash.Hash{}, 0, nil
		},
		UserAgentName:    "simpeer",
		UserAgentVersion: "0.1.0",
	}
}
