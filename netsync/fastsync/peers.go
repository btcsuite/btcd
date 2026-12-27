// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/netsync/blockfetch"
	"github.com/btcsuite/btcd/netsync/dialer"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	dialTimeout      = 5 * time.Second
	handshakeTimeout = 10 * time.Second
	headersTimeout   = 20 * time.Second
)

// peerPool keeps a number of connections open and turns their messages into
// events. The pure core of dialer chooses the nodes.
type peerPool struct {
	ctx    context.Context
	cancel context.CancelFunc
	opts   *Config
	chain  *headerChain

	// headers receives every headers message during the header sync.
	headers chan headersMsg

	mu     sync.Mutex
	dialer *dialer.Core
	peers  map[blockfetch.PeerID]*peer.Peer
	nextID blockfetch.PeerID

	// gave has the peers that were asked for blocks, and whether they sent any.
	gave map[blockfetch.PeerID]bool

	// dropped holds the peers that the download core wanted to be rid of.
	dropped map[blockfetch.PeerID]bool

	// events is nil until the blocks are wanted.
	events chan<- event

	// announce is held while a peer is added or removed, so that start
	// neither misses a peer nor announces it twice. The receiver of the
	// events never takes it, since the holder may be waiting for them.
	announce sync.Mutex

	// changed is signaled when a peer is added.
	changed chan struct{}
}

type headersMsg struct {
	peer    *peer.Peer
	headers []*wire.BlockHeader
}

func newPeerPool(ctx context.Context, opts *Config,
	chain *headerChain) *peerPool {

	ctx, cancel := context.WithCancel(ctx)
	p := &peerPool{
		ctx: ctx, cancel: cancel, opts: opts, chain: chain,
		headers: make(chan headersMsg),
		dialer: dialer.New(
			dialer.DefaultConfig(opts.Peers),
			rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())),
		),
		peers:   make(map[blockfetch.PeerID]*peer.Peer),
		gave:    make(map[blockfetch.PeerID]bool),
		dropped: make(map[blockfetch.PeerID]bool),
		changed: make(chan struct{}, 1),
	}
	addrs := opts.Connect
	if len(addrs) == 0 {
		addrs = opts.AddPeers
	}
	var chosen []dialer.Node
	for _, addr := range addrs {
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, opts.Params.DefaultPort)
		}
		chosen = append(chosen, dialer.Node{Addr: addr})
	}
	p.dial(dialer.Learned{Nodes: chosen})
	if len(opts.Connect) == 0 && !opts.NoSeeds {
		for _, seed := range opts.Params.DNSSeeds {
			go p.lookup(seed)
		}
	}
	go p.dialLoop()

	return p
}

func (p *peerPool) lookup(seed chaincfg.DNSSeed) {
	ips, err := p.opts.Lookup(seed.Host)
	if err != nil {
		log.Infof("seed %s: %v", seed.Host, err)
	}
	port, err := strconv.ParseUint(p.opts.Params.DefaultPort, 10, 16)
	if err != nil {
		return
	}
	var nodes []dialer.Node
	for _, ip := range ips {
		if node, ok := publicNode(ip, uint16(port)); ok {
			nodes = append(nodes, node)
		}
	}
	p.dial(dialer.Learned{Source: "seed " + seed.Host, Nodes: nodes})
}

// publicNode returns the node at an address that somebody else has named. It
// returns false if the address isn't one of the public internet, where a
// connection could reach this machine or its neighbors.
func publicNode(ip net.IP, port uint16) (dialer.Node, bool) {
	if ip.To16() == nil {
		return dialer.Node{}, false
	}
	addr := wire.NetAddressV2FromBytes(time.Time{}, 0, ip, port)
	if !addrmgr.IsRoutable(addr) {
		return dialer.Node{}, false
	}

	return dialer.Node{
		Addr:  net.JoinHostPort(ip.String(), strconv.Itoa(int(port))),
		Group: addrmgr.GroupKey(addr),
	}, true
}

// sourceOf names a peer as a source of addresses. Peers of the same network are
// one source.
func sourceOf(remote *peer.Peer) string {
	host, _, err := net.SplitHostPort(remote.Addr())
	if err != nil {
		return "peer"
	}
	node, _ := publicNode(net.ParseIP(host), 0)

	return "peer " + node.Group
}

// dial steps the core of the dialer and opens the connections it asks for.
func (p *peerPool) dial(event dialer.Event) {
	p.mu.Lock()
	dials := p.dialer.Step(time.Now(), event)
	p.mu.Unlock()
	for _, d := range dials {
		go func() {
			useful := p.connect(d.Addr)
			p.dial(dialer.Closed{Addr: d.Addr, Useful: useful})
		}()
	}
}

// dialLoop fills the slots of connections that have ended.
func (p *peerPool) dialLoop() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			p.dial(dialer.Tick{})
		case <-p.ctx.Done():
			return
		}
	}
}

// connect returns when the connection has ended, and whether it was of use.
func (p *peerPool) connect(addr string) (useful bool) {
	conn, err := p.opts.Dial("tcp", addr, dialTimeout)
	if err != nil {
		return false
	}
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	p.mu.Unlock()

	verack := make(chan struct{})
	var once sync.Once
	remote, err := peer.NewOutboundPeer(&peer.Config{
		UserAgentName:    "btcd-deltasync",
		UserAgentVersion: "0.0.1",
		ChainParams:      p.opts.Params,
		DisableRelayTx:   true,
		TrickleInterval:  10 * time.Second,

		// Nobody can connect to this node, so there is nothing to
		// detect, and tests run both ends in one process.
		AllowSelfConns: true,

		// The download core has its own idea of a stalled peer.
		DisableStallHandler: true,
		Listeners: peer.MessageListeners{
			OnVerAck: func(*peer.Peer, *wire.MsgVerAck) {
				once.Do(func() { close(verack) })
			},
			OnHeaders: func(r *peer.Peer, msg *wire.MsgHeaders) {
				select {
				case p.headers <- headersMsg{r, msg.Headers}:
				case <-r.Done():
				case <-p.ctx.Done():
				case <-time.After(headersTimeout):
				}
			},
			OnBlock: func(r *peer.Peer, msg *wire.MsgBlock,
				buf []byte) {

				p.onBlock(id, r, msg, buf)
			},
			OnNotFound: func(_ *peer.Peer, msg *wire.MsgNotFound) {
				for _, inv := range msg.InvList {
					height, err := p.chain.HeaderHeightByHash(
						inv.Hash)
					if err == nil {
						p.send(event{Event: blockfetch.NotFound{
							Peer: id, Height: height,
						}})
					}
				}
			},
			OnAddr: func(r *peer.Peer, msg *wire.MsgAddr) {
				// Nobody else is wanted if the user has said
				// whom to connect to.
				if len(p.opts.Connect) > 0 {
					return
				}
				var nodes []dialer.Node
				for _, a := range msg.AddrList {
					node, ok := publicNode(a.IP, a.Port)
					if ok {
						nodes = append(nodes, node)
					}
				}
				p.dial(dialer.Learned{
					Source: sourceOf(r), Nodes: nodes,
				})
			},
		},
	}, conn.RemoteAddr().String())
	if err != nil {
		_ = conn.Close()
		return false
	}
	remote.AssociateConnection(conn)
	defer remote.Disconnect()
	select {
	case <-verack:
	case <-remote.Done():
		return false
	case <-time.After(handshakeTimeout):
		return false
	case <-p.ctx.Done():
		return false
	}

	const services = wire.SFNodeNetwork | wire.SFNodeWitness
	if remote.Services()&services != services {
		return false
	}
	if len(p.opts.Connect) == 0 {
		remote.QueueMessage(wire.NewMsgGetAddr(), nil)
	}

	p.announce.Lock()
	p.mu.Lock()
	p.peers[id] = remote
	p.mu.Unlock()
	p.send(p.up(id, remote))
	p.announce.Unlock()
	select {
	case p.changed <- struct{}{}:
	default:
	}

	select {
	case <-remote.Done():
	case <-p.ctx.Done():
	}
	p.announce.Lock()
	p.mu.Lock()
	delete(p.peers, id)

	// A node that has reached its upload limit accepts connections, but ends them
	// as soon as it is asked for an old block.
	gave, asked := p.gave[id]
	useful = !p.dropped[id] && (gave || !asked)
	delete(p.dropped, id)
	delete(p.gave, id)
	p.mu.Unlock()
	p.send(event{Event: blockfetch.PeerDown{Peer: id}})
	p.announce.Unlock()

	return useful
}

// up announces a peer to the download core, if that has started.
func (p *peerPool) up(id blockfetch.PeerID, remote *peer.Peer) event {
	p.mu.Lock()
	started := p.events != nil
	p.mu.Unlock()
	if started {
		log.Infof("peer %d: %s %s, height %d", id, remote.Addr(),
			remote.UserAgent(), remote.LastBlock())
	}

	return event{Event: blockfetch.PeerUp{
		Peer: id, Best: remote.LastBlock(),
	}}
}

// onBlock passes a block on and waits until there is memory for the next one.
// The peer's messages are handled one after the other, so nothing more is read
// from the connection meanwhile.
func (p *peerPool) onBlock(id blockfetch.PeerID, remote *peer.Peer,
	msg *wire.MsgBlock, buf []byte) {

	height, err := p.chain.HeaderHeightByHash(msg.BlockHash())
	if err != nil {
		return
	}

	// A height names a block of the best header chain only.
	hash, err := p.chain.HeaderHashByHeight(height)
	if err != nil || *hash != msg.BlockHash() {
		return
	}
	p.mu.Lock()
	p.gave[id] = true
	p.mu.Unlock()
	answered := make(chan struct{})
	sent := p.send(event{
		Event: blockfetch.Arrived{
			Peer: id, Height: height, Size: footprint(msg, buf),
		},
		block:    btcutil.NewBlockFromBlockAndBytes(msg, buf),
		origin:   newOrigin(id, remote, buf),
		answered: answered,
	})
	if !sent {
		return
	}
	select {
	case <-answered:
	case <-remote.Done():
	case <-p.ctx.Done():
	}
}

// send returns whether the event was sent.
func (p *peerPool) send(e event) bool {
	p.mu.Lock()
	events := p.events
	p.mu.Unlock()
	if events == nil {
		return false
	}
	select {
	case events <- e:
		return true
	case <-p.ctx.Done():
		return false
	}
}

// start announces the peers, and every later change, on the channel. The caller
// must not be the one who reads the channel.
func (p *peerPool) start(events chan<- event) {
	p.announce.Lock()
	defer p.announce.Unlock()

	p.mu.Lock()
	p.events = events
	peers := maps.Clone(p.peers)
	p.mu.Unlock()
	for id, remote := range peers {
		p.send(p.up(id, remote))
	}
}

func (p *peerPool) stop() { p.cancel() }

func (p *peerPool) request(id blockfetch.PeerID, heights []int32) {
	remote := p.get(id)
	if remote == nil {
		return
	}
	msg := wire.NewMsgGetDataSizeHint(uint(len(heights)))
	for _, height := range heights {
		hash, err := p.chain.HeaderHashByHeight(height)
		if err != nil {
			continue
		}
		_ = msg.AddInvVect(wire.NewInvVect(
			wire.InvTypeWitnessBlock, hash,
		))
	}
	p.mu.Lock()
	if p.peers[id] != nil && !p.gave[id] {
		p.gave[id] = false
	}
	p.mu.Unlock()
	remote.QueueMessage(msg, nil)
}

func (p *peerPool) disconnect(id blockfetch.PeerID, reason string) {
	if remote := p.get(id); remote != nil {
		log.Infof("peer %d: disconnecting %s: %s", id, remote.Addr(),
			reason)
		p.mu.Lock()
		p.dropped[id] = true
		p.mu.Unlock()
		remote.Disconnect()
	}
}

func (p *peerPool) get(id blockfetch.PeerID) *peer.Peer {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.peers[id]
}

// syncHeaders asks one peer after the other for headers, until enough of them
// have nothing new.
func (p *peerPool) syncHeaders(ctx context.Context) error {
	const want = 3
	asked := make(map[*peer.Peer]bool)
	agreed := 0
	deadline := time.Now().Add(2 * time.Minute)
	for agreed < want && time.Now().Before(deadline) {
		var next *peer.Peer
		p.mu.Lock()
		for _, remote := range p.peers {
			if !asked[remote] {
				next = remote
			}
		}
		numPeers := len(p.peers)
		p.mu.Unlock()
		if next == nil {
			// With fixed peers there may be fewer than wanted.
			if n := len(p.opts.Connect); n > 0 && agreed > 0 &&
				agreed >= min(numPeers, n) {

				return nil
			}
			select {
			case <-p.changed:
			case <-time.After(time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		asked[next] = true
		if err := p.headersFrom(ctx, next); err != nil {
			log.Infof("headers from %s: %v", next.Addr(), err)
			p.mu.Lock()
			for id, remote := range p.peers {
				if remote == next {
					p.dropped[id] = true
				}
			}
			p.mu.Unlock()
			next.Disconnect()
			continue
		}
		agreed++
	}
	if agreed == 0 {
		return ErrNoPeers
	}

	return nil
}

func (p *peerPool) headersFrom(ctx context.Context, from *peer.Peer) error {
	for {
		locator, err := p.chain.LatestBlockLocatorByHeader()
		if err != nil {
			return err
		}
		err = from.PushGetHeadersMsg(locator, &chainhash.Hash{})
		if err != nil {
			return err
		}
		timeout := time.After(headersTimeout)
		var msg headersMsg
		for msg.peer != from {
			select {
			case msg = <-p.headers:
			case <-timeout:
				return errors.New("timeout")
			case <-from.Done():
				return errors.New("disconnected")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		_, before := p.chain.BestHeader()
		if err := p.chain.add(msg.headers); err != nil {
			return err
		}
		_, after := p.chain.BestHeader()
		if len(msg.headers) < wire.MaxBlockHeadersPerMsg ||
			after == before {

			return nil
		}
	}
}
