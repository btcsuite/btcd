// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

// The test in this file runs the sync manager against one honest node and a few
// that behave at random: they claim any height, stay silent, send other
// branches, made-up hashes and broken messages, and come and go. Whatever they
// do, the manager must reach the honest tip and keep the honest peer.
//
// The peers are real ones, connected over pipes in a synctest bubble, so the
// requests of the manager are the ones that would go over the network and time
// costs nothing. The seed decides what the nodes do, but the manager picks its
// sync peer at random, so a failing seed may have to be run a few times.

import (
	"flag"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

var (
	syncSeeds = flag.Int("sync.seeds", 20, "runs of the random sync test")
	syncSeed  = flag.Int("sync.seed", 0, "first seed of the random sync test")
	syncTrace = flag.Bool("sync.trace", false, "log what happens")
	syncLong  = flag.Int("sync.long", 0, "blocks added to every chain")
)

type simConn struct {
	net.Conn
	port int

	out    chan []byte
	closed chan struct{}
	once   *sync.Once
}

// newSimConn gives a pipe the buffer of a socket, without which the two ends
// stop each other when both write at once.
func newSimConn(conn net.Conn, port int) simConn {
	c := simConn{
		Conn: conn, port: port, out: make(chan []byte, 10_000),
		closed: make(chan struct{}), once: new(sync.Once),
	}
	go func() {
		for {
			select {
			case b := <-c.out:
				if _, err := c.Conn.Write(b); err != nil {
					return
				}
			case <-c.closed:
				return
			}
		}
	}()

	return c
}

func (c simConn) Write(b []byte) (int, error) {
	select {
	case c.out <- append([]byte(nil), b...):
		return len(b), nil
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c simConn) Close() error {
	c.once.Do(func() { close(c.closed) })

	return c.Conn.Close()
}

func (c simConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18444}
}

func (c simConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2), Port: c.port}
}

const (
	saltHonest = iota
	saltFork
	saltBad
)

// simChain is a branch of blocks, the genesis block left out.
type simChain []*btcutil.Block

func (c simChain) extend(t *testing.T, params *chaincfg.Params, height int32,
	when time.Time, salt byte) simChain {

	prev := *params.GenesisHash
	if height > 1 {
		prev = *c[height-2].Hash()
	}
	coinbase := createTestCoinbase(height, params)
	coinbase.TxOut[0].PkScript = append(
		coinbase.TxOut[0].PkScript, 0x01, salt,
	)
	// A block of the bad branch pays itself more than it may, which only
	// shows once the block is connected.
	if salt == saltBad {
		coinbase.TxOut[0].Value *= 2
	}
	header := wire.BlockHeader{
		Version: 4, PrevBlock: prev, MerkleRoot: coinbase.TxHash(),
		Timestamp: when.Truncate(time.Second),
		Bits:      params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, params))
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header: header, Transactions: []*wire.MsgTx{coinbase},
	})
	block.SetHeight(height)

	return append(c[:height-1:height-1], block)
}

// after returns the blocks that follow the first locator hash of the branch.
func (c simChain) after(locator []*chainhash.Hash, stop chainhash.Hash,
	limit int) simChain {

	start := 0
find:
	for _, hash := range locator {
		for i, block := range c {
			if *block.Hash() == *hash {
				start = i + 1
				break find
			}
		}
	}
	end := start
	for end < len(c) && end-start < limit {
		end++
		if *c[end-1].Hash() == stop {
			break
		}
	}

	return c[start:end]
}

func (c simChain) find(hash chainhash.Hash) *btcutil.Block {
	for _, block := range c {
		if *block.Hash() == hash {
			return block
		}
	}

	return nil
}

// simPeer is a node as the sync manager sees it, and the other end of its
// connection, which records what the manager asks for.
type simPeer struct {
	name          string
	local, remote *peerpkg.Peer
	honest        bool
	chain         simChain

	mu    sync.Mutex
	asked []wire.Message
}

func (p *simPeer) record(msg wire.Message) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.asked = append(p.asked, msg)
}

func (p *simPeer) take() []wire.Message {
	p.mu.Lock()
	defer p.mu.Unlock()

	asked := p.asked
	p.asked = nil

	return asked
}

type simulation struct {
	t       *testing.T
	rng     *rand.Rand
	sm      *SyncManager
	params  *chaincfg.Params
	honest  simChain
	fork    simChain
	bad     simChain
	peers   []*simPeer
	start   time.Time
	nextNum int
}

func (s *simulation) tracef(format string, args ...any) {
	if *syncTrace {
		s.t.Logf("%8s h=%d ibd=%v sync=%v | %s",
			time.Since(s.start).Truncate(time.Second),
			s.sm.chain.BestSnapshot().Height, s.sm.ibdMode,
			s.name(s.sm.syncPeer), fmt.Sprintf(format, args...))
	}
}

func (s *simulation) name(peer *peerpkg.Peer) string {
	for _, p := range s.peers {
		if p.local == peer {
			return p.name
		}
	}

	return "-"
}

func (s *simulation) connect(honest bool, claim int32, chain simChain) {
	s.nextNum++
	p := &simPeer{
		name: fmt.Sprintf("bad%d", s.nextNum), honest: honest,
		chain: chain,
	}
	if honest {
		p.name = "honest"
	}
	services := wire.SFNodeNetwork | wire.SFNodeWitness
	p.local = peerpkg.NewInboundPeer(&peerpkg.Config{
		ChainParams: s.params, Services: services,
		AllowSelfConns: true, DisableStallHandler: true,
	})
	remote, err := peerpkg.NewOutboundPeer(&peerpkg.Config{
		ChainParams: s.params, Services: services,
		AllowSelfConns: true, DisableStallHandler: true,
		NewestBlock: func() (*chainhash.Hash, int32, error) {
			return &chainhash.Hash{}, claim, nil
		},
		Listeners: peerpkg.MessageListeners{
			OnGetHeaders: func(_ *peerpkg.Peer,
				m *wire.MsgGetHeaders) {

				p.record(m)
			},
			OnGetBlocks: func(_ *peerpkg.Peer,
				m *wire.MsgGetBlocks) {

				p.record(m)
			},
			OnGetData: func(_ *peerpkg.Peer, m *wire.MsgGetData) {
				p.record(m)
			},
		},
	}, "127.0.0.1:18444")
	require.NoError(s.t, err)
	p.remote = remote

	a, b := net.Pipe()
	p.local.AssociateConnection(newSimConn(a, 20000+s.nextNum))
	p.remote.AssociateConnection(newSimConn(b, 18444))
	synctest.Wait()
	require.True(s.t, p.local.VerAckReceived(), "no handshake")

	s.peers = append(s.peers, p)
	s.tracef("%s connects, claims %d", p.name, claim)
	s.sm.handleNewPeerMsg(p.local)
}

// reap tells the manager about the connections that have ended.
func (s *simulation) reap() {
	for i := 0; i < len(s.peers); i++ {
		p := s.peers[i]
		select {
		case <-p.local.Done():
		default:
			continue
		}
		require.False(s.t, p.honest, "seed lost the honest peer after %v",
			time.Since(s.start))
		p.remote.Disconnect()
		s.tracef("%s is gone", p.name)
		s.sm.handleDonePeerMsg(p.local)
		s.peers = append(s.peers[:i], s.peers[i+1:]...)
		i--
	}
}

func (s *simulation) headers(p *simPeer, blocks simChain) {
	msg := wire.NewMsgHeaders()
	blocks = blocks[:min(len(blocks), wire.MaxBlockHeadersPerMsg)]
	for _, block := range blocks {
		header := block.MsgBlock().Header
		require.NoError(s.t, msg.AddBlockHeader(&header))
	}
	s.tracef("%s sends %d headers", p.name, len(msg.Headers))
	s.sm.handleHeadersMsg(&headersMsg{headers: msg, peer: p.local})
}

func (s *simulation) inv(p *simPeer, hashes []*chainhash.Hash) {
	msg := wire.NewMsgInv()
	for _, hash := range hashes {
		require.NoError(s.t, msg.AddInvVect(
			wire.NewInvVect(wire.InvTypeBlock, hash),
		))
	}
	s.tracef("%s announces %d", p.name, len(msg.InvList))
	s.sm.handleInvMsg(&invMsg{inv: msg, peer: p.local})
}

func (s *simulation) block(p *simPeer, block *btcutil.Block) {
	copied := btcutil.NewBlock(block.MsgBlock())
	s.tracef("%s sends block %d", p.name, block.Height())
	s.sm.handleBlockMsg(&blockMsg{block: copied, peer: p.local})
}

func (s *simulation) notFound(p *simPeer, list []*wire.InvVect) {
	msg := wire.NewMsgNotFound()
	for _, iv := range list {
		require.NoError(s.t, msg.AddInvVect(iv))
	}
	s.tracef("%s says notfound %d", p.name, len(list))
	s.sm.handleNotFoundMsg(&notFoundMsg{notFound: msg, peer: p.local})
}

func hashesOf(blocks simChain) []*chainhash.Hash {
	hashes := make([]*chainhash.Hash, len(blocks))
	for i, block := range blocks {
		hashes[i] = block.Hash()
	}

	return hashes
}

// mutated returns the block with its transaction twice, which has the same
// hash.
func mutated(block *btcutil.Block) *btcutil.Block {
	msg := *block.MsgBlock()
	msg.Transactions = append(msg.Transactions[:1:1], msg.Transactions[0])
	copied := btcutil.NewBlock(&msg)
	copied.SetHeight(block.Height())

	return copied
}

// anyOf returns the block of some branch with the hash.
func (s *simulation) anyOf(hash chainhash.Hash) *btcutil.Block {
	for _, chain := range []simChain{s.honest, s.fork, s.bad} {
		if block := chain.find(hash); block != nil {
			return block
		}
	}

	return nil
}

// answer replies to a request as the node would, which for a node that isn't
// honest is any way at all.
func (s *simulation) answer(p *simPeer, request wire.Message) {
	chain := p.chain
	if p.honest {
		chain = s.honest
	}
	gone := func() bool {
		select {
		case <-p.local.Done():
			return true
		default:
			return false
		}
	}
	// What a bad node does with a request: nothing, something empty, part
	// of the answer, or the answer.
	mood := 3
	if !p.honest {
		mood = s.rng.Intn(4)
	}
	s.tracef("%s is asked: %s", p.name, request.Command())

	switch m := request.(type) {
	case *wire.MsgGetHeaders:
		reply := chain.after(
			m.BlockLocatorHashes, m.HashStop,
			wire.MaxBlockHeadersPerMsg,
		)
		switch mood {
		case 0:
			return
		case 1:
			reply = nil
		case 2:
			reply = reply[:s.rng.Intn(len(reply)+1)]
		}
		s.headers(p, reply)

	case *wire.MsgGetBlocks:
		reply := chain.after(
			m.BlockLocatorHashes, m.HashStop, wire.MaxBlocksPerMsg,
		)
		switch mood {
		case 0:
			return
		case 1:
			made := chainhash.Hash{byte(s.rng.Int()), 0xee}
			s.inv(p, []*chainhash.Hash{&made})
			return
		case 2:
			reply = reply[:s.rng.Intn(len(reply)+1)]
		}
		if len(reply) > 0 {
			s.inv(p, hashesOf(reply))
		}

	case *wire.MsgGetData:
		for _, iv := range m.InvList {
			if gone() {
				return
			}
			block := chain.find(iv.Hash)
			if block == nil {
				block = s.anyOf(iv.Hash)
			}
			if !p.honest {
				switch s.rng.Intn(8) {
				case 0, 1:
					continue
				case 2:
					s.notFound(p, []*wire.InvVect{iv})
					continue
				case 3:
					if block != nil {
						s.block(p, mutated(block))
						continue
					}
				}
			}
			if block == nil {
				s.notFound(p, []*wire.InvVect{iv})
				continue
			}
			s.block(p, block)
		}
	}
}

// misbehave does something that nobody has asked for.
func (s *simulation) misbehave(p *simPeer) {
	pick := func(c simChain) simChain {
		from := s.rng.Intn(len(c))
		return c[from : from+1+s.rng.Intn(len(c)-from)]
	}
	any := func() simChain {
		return []simChain{s.honest, s.fork, s.bad}[s.rng.Intn(3)]
	}
	switch s.rng.Intn(16) {
	case 0:
		s.inv(p, hashesOf(pick(s.fork)))
	case 1:
		s.inv(p, hashesOf(pick(s.honest)))
	case 2:
		made := chainhash.Hash{byte(s.rng.Int()), 0xdd}
		s.inv(p, []*chainhash.Hash{&made})
	case 3:
		s.headers(p, pick(s.fork))
	case 4:
		s.headers(p, pick(s.honest))
	case 5:
		s.headers(p, nil)
	case 6:
		s.notFound(p, []*wire.InvVect{wire.NewInvVect(
			wire.InvTypeBlock, s.honest[s.rng.Intn(
				len(s.honest))].Hash(),
		)})
	case 7:
		s.tracef("%s hangs up", p.name)
		p.local.Disconnect()
	case 8:
		s.headers(p, pick(s.bad))
	case 9:
		s.inv(p, hashesOf(pick(s.bad)))
	case 10:
		chain := any()
		s.block(p, chain[s.rng.Intn(len(chain))])
	case 11:
		chain := any()
		s.block(p, mutated(chain[s.rng.Intn(len(chain))]))
	case 12:
		// Headers that don't follow one another.
		blocks := append(simChain(nil), pick(any())...)
		s.rng.Shuffle(len(blocks), func(i, j int) {
			blocks[i], blocks[j] = blocks[j], blocks[i]
		})
		s.headers(p, blocks)
	case 13:
		// Orphans, and then their names many times over.
		chain := any()
		var sent simChain
		for range 1 + s.rng.Intn(8) {
			block := chain[s.rng.Intn(len(chain))]
			s.inv(p, []*chainhash.Hash{block.Hash()})
			s.block(p, block)
			sent = append(sent, block)
		}
		s.inv(p, hashesOf(sent))
	}
}

// run returns what went wrong, or an empty string.
func (s *simulation) run() string {
	height := int32(len(s.honest))
	s.connect(true, height, s.honest)

	const (
		limit     = 6 * time.Hour
		newBlocks = 10 * time.Minute
	)
	lastStall, lastBlock := time.Now(), time.Now()
	for time.Since(s.start) < limit {
		synctest.Wait()
		s.reap()

		// Bad nodes come at any time.
		if len(s.peers) < 4 && s.rng.Intn(8) == 0 {
			claim := int32(s.rng.Intn(3 * int(height)))
			var chain simChain
			switch s.rng.Intn(3) {
			case 0:
				chain = s.fork
			case 1:
				chain = s.honest[:s.rng.Intn(len(s.honest))]
			case 2:
				chain = s.bad
			}
			s.connect(false, claim, chain)
		}

		peers := append([]*simPeer(nil), s.peers...)
		s.rng.Shuffle(len(peers), func(i, j int) {
			peers[i], peers[j] = peers[j], peers[i]
		})
		for _, p := range peers {
			// A bad node is free to drop requests, and one that
			// answered them all could be asked twice as much each
			// time.
			asked := p.take()
			if !p.honest && len(asked) > 4 {
				asked = asked[len(asked)-4:]
			}
			for _, request := range asked {
				select {
				case <-p.local.Done():
				default:
					s.answer(p, request)
				}
			}
			select {
			case <-p.local.Done():
				continue
			default:
			}
			if !p.honest && s.rng.Intn(4) == 0 {
				s.misbehave(p)
			}
		}

		time.Sleep(time.Duration(1+s.rng.Intn(20)) * time.Second)
		synctest.Wait()
		s.reap()
		if time.Since(lastStall) >= stallSampleInterval {
			lastStall = time.Now()
			s.sm.handleStallSample()
		}

		// The honest node finds a block now and then, and says so.
		if time.Since(lastBlock) >= newBlocks {
			lastBlock = time.Now()
			behind := height - s.sm.chain.BestSnapshot().Height
			if time.Since(s.start) > limit/2 && behind > 0 {
				return fmt.Sprintf("still %d blocks behind "+
					"after %v, sync peer %s, ibd %v",
					behind, limit/2,
					s.name(s.sm.syncPeer), s.sm.ibdMode)
			}
			height++
			s.honest = s.honest.extend(
				s.t, s.params, height, time.Now(), 0,
			)
			for _, p := range s.peers {
				if !p.honest {
					continue
				}
				p.local.UpdateLastBlockHeight(height - 1)
				s.inv(p, hashesOf(s.honest[height-1:]))
			}
		}
	}

	return ""
}

func runSimulation(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil

	// The clock of a bubble starts in 2000, which is before the genesis
	// block.
	const epoch = 1_800_000_000
	length := int32(20 + rng.Intn(100) + *syncLong)

	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Unix(epoch, 0)))

		var honest, fork simChain
		for h := int32(1); h <= length; h++ {
			when := time.Now().Add(
				time.Duration(h-length) * time.Minute,
			)
			honest = honest.extend(t, &params, h, when, saltHonest)
		}
		forkAt := int32(rng.Intn(int(length) - 1))
		forkLen := forkAt + 1 + int32(rng.Intn(int(length-forkAt)))
		fork = honest[:forkAt]
		for h := forkAt + 1; h < forkLen; h++ {
			when := time.Now().Add(
				time.Duration(h-length) * time.Minute,
			)
			fork = fork.extend(t, &params, h, when, saltFork)
		}
		if len(fork) == 0 {
			fork = honest[:1]
		}

		// The bad branch is longer than the honest one.
		bad := honest[:forkAt]
		for h := forkAt + 1; h <= length+int32(rng.Intn(30)); h++ {
			when := time.Now().Add(
				time.Duration(h-length) * time.Minute,
			)
			bad = bad.extend(t, &params, h, when, saltBad)
		}
		if rng.Intn(2) == 0 {
			at := 1 + rng.Intn(int(length))
			params.Checkpoints = []chaincfg.Checkpoint{{
				Height: int32(at), Hash: honest[at-1].Hash(),
			}}
		}

		// The database starts goroutines, which belong in the bubble.
		sm, tearDown := makeMockSyncManager(t, &params)
		// Goroutines of the database take a moment to end after it
		// is closed.
		defer time.Sleep(time.Minute)
		defer tearDown()

		s := &simulation{
			t: t, rng: rng, sm: sm, params: &params,
			honest: honest, fork: fork, bad: bad,
			start: time.Now(),
		}

		// The node may have synced part of the way before.
		if rng.Intn(3) == 0 {
			for _, block := range honest[:rng.Intn(int(length))] {
				_, _, err := sm.chain.ProcessBlock(
					btcutil.NewBlock(block.MsgBlock()),
					blockchain.BFNone,
				)
				require.NoError(t, err)
			}
		}
		defer func() {
			for _, p := range s.peers {
				p.local.Disconnect()
				p.remote.Disconnect()
			}
			synctest.Wait()
		}()
		if problem := s.run(); problem != "" {
			t.Errorf("seed %d, length %d, checkpoints %d: %s",
				seed, length, len(params.Checkpoints), problem)
		}
	})
}

// TestSyncWithHostilePeers runs the simulation for a number of seeds.
func TestSyncWithHostilePeers(t *testing.T) {
	for i := range *syncSeeds {
		seed := *syncSeed + i
		t.Run(strings.ReplaceAll(fmt.Sprintf("seed %d", seed), " ", "_"),
			func(t *testing.T) {
				runSimulation(t, int64(seed))
			})
		if t.Failed() {
			break
		}
	}
}
