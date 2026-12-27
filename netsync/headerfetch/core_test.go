// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package headerfetch

import (
	"encoding/binary"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

const full = wire.MaxBlockHeadersPerMsg

// chain is a chain of a simulation. It shares the first fork headers with the longest
// one. The hash of a header says which chain and height it has.
type chain struct{ id, fork, length int }

func (c chain) hash(height int) chainhash.Hash {
	var h chainhash.Hash
	id := c.id
	if height <= c.fork {
		id = 1
	}
	binary.LittleEndian.PutUint32(h[:], uint32(id))
	binary.LittleEndian.PutUint32(h[4:], uint32(height))

	return h
}

// has returns the height of a block, if it is in the chain.
func (c chain) has(h chainhash.Hash) (int, bool) {
	height := int(binary.LittleEndian.Uint32(h[4:]))
	return height, height <= c.length && c.hash(height) == h
}

type behavior int

const (
	honest  behavior = iota
	silent           // never answers
	leaving          // closes the connection after some answers
	invalid          // sends a bad header at some height
	numBehaviors
)

type simPeer struct {
	chain    chain
	behavior behavior
	latency  time.Duration
	answers  int
	badAt    int
	gone     bool
	open     bool
}

type message struct {
	at    time.Duration
	event func() Event
}

// sim runs a core against simulated peers in virtual time. The best chain is the
// longest one.
type sim struct {
	t       *testing.T
	core    *Core
	now     time.Duration
	queue   []message
	peers   map[PeerID]*simPeer
	arrived map[PeerID][2]int

	// valid is the height that each chain was checked up to.
	best      chain
	bestTip   int
	perCheck  time.Duration
	checkFree time.Duration
	checks    int
	valid     map[chainhash.Hash]bool
	requests  map[PeerID]int
	done      bool
}

func newSim(t *testing.T, cfg Config, perCheck time.Duration) *sim {
	return &sim{
		t: t, core: New(cfg), peers: make(map[PeerID]*simPeer),
		arrived: make(map[PeerID][2]int), perCheck: perCheck,
		best:     chain{id: 1},
		valid:    map[chainhash.Hash]bool{chain{id: 1}.hash(0): true},
		requests: make(map[PeerID]int),
	}
}

func (s *sim) after(d time.Duration, event func() Event) {
	s.queue = append(s.queue, message{s.now + d, event})
}

func (s *sim) add(at time.Duration, p *simPeer) PeerID {
	id := PeerID(len(s.peers) + 1)
	s.peers[id] = p
	s.after(at, func() Event { return PeerUp{id} })

	return id
}

func (s *sim) request(e Request) {
	p := s.peers[e.Peer]
	require.False(s.t, p.gone, "request to a lost peer")
	require.False(s.t, p.open, "two requests to one peer")
	p.open = true
	s.requests[e.Peer]++
	if p.behavior == silent {
		return
	}

	// The peer goes on after the last block of the locator that it knows.
	tip := s.best.hash(s.bestTip)
	from, ok := p.chain.has(e.After)
	if e.After == (chainhash.Hash{}) || !ok {
		if from, ok = p.chain.has(tip); !ok {
			from = min(p.chain.fork, s.best.fork, s.bestTip,
				p.chain.length)
		}
	}
	count := min(full, p.chain.length-from)
	s.after(p.latency, func() Event {
		if p.gone {
			return nil
		}
		p.open = false
		p.answers++
		if p.behavior == leaving && p.answers > 5 {
			p.gone = true
			return PeerDown{e.Peer}
		}
		s.arrived[e.Peer] = [2]int{from, count}

		return Arrived{
			Peer: e.Peer, Count: count, Parent: p.chain.hash(from),
			Last: p.chain.hash(from + count),
		}
	})
}

// check checks headers after the ones before, and one message at a time.
func (s *sim) check(e Check) {
	s.checks++
	require.LessOrEqual(s.t, s.checks, s.core.cfg.MaxChecks+len(s.peers))
	p, at := s.peers[e.Peer], s.arrived[e.Peer]
	require.Equal(s.t, at[1], e.Count)
	s.checkFree = max(s.checkFree, s.now) + s.perCheck
	s.after(s.checkFree-s.now, func() Event {
		s.checks--
		result := Checked{Check: e}
		if !s.valid[p.chain.hash(at[0])] {
			return result
		}
		for h := at[0] + 1; h <= at[0]+at[1]; h++ {
			if p.behavior == invalid && h == p.badAt {
				return result
			}
			s.valid[p.chain.hash(h)] = true
			if h > s.bestTip {
				s.best, s.bestTip = p.chain, h
				result.Better = true
			}
		}
		result.Valid = true

		return result
	})
}

// run returns how long the download takes.
func (s *sim) run() time.Duration {
	var tick func() Event
	tick = func() Event {
		s.after(100*time.Millisecond, tick)
		return Tick{}
	}
	s.after(0, tick)
	for !s.done {
		next := 0
		for i, m := range s.queue {
			if m.at < s.queue[next].at {
				next = i
			}
		}
		m := s.queue[next]
		s.queue = append(s.queue[:next], s.queue[next+1:]...)
		s.now = m.at
		require.Less(s.t, s.now, time.Hour, "stuck at %d", s.bestTip)
		event := m.event()
		if event == nil {
			continue
		}
		for _, effect := range s.core.Step(
			time.Unix(1, 0).Add(s.now), event) {

			switch e := effect.(type) {
			case Request:
				s.request(e)
			case Check:
				s.check(e)
			case Disconnect:
				p := s.peers[e.Peer]
				require.NotEqual(s.t, honest, p.behavior, e.Reason)
				p.gone = true
			case Done:
				s.done = true
			}
		}
	}

	return s.now
}

// TestBestChain checks that the longest chain is found, whatever most of the peers do,
// as long as one peer with that chain is honest.
func TestBestChain(t *testing.T) {
	t.Parallel()

	for seed := range uint64(1000) {
		rng := rand.New(rand.NewPCG(seed, 0))
		length := rng.IntN(30 * full)
		if rng.IntN(4) == 0 {
			length = rng.IntN(3) * full
		}
		s := newSim(t, DefaultConfig(), time.Duration(rng.IntN(50))*
			time.Millisecond)
		s.core.cfg.Fixed = rng.IntN(2) == 0
		latency := func() time.Duration {
			return time.Duration(1+rng.IntN(400)) * time.Millisecond
		}
		s.add(0, &simPeer{chain: chain{1, 0, length}, latency: latency()})
		for i := range rng.IntN(8) {
			// Others have a part of the chain, or a shorter branch.
			other := chain{1, 0, length}
			switch rng.IntN(3) {
			case 0:
				other.length = rng.IntN(length + 1)
			case 1:
				fork := rng.IntN(length + 1)
				other = chain{i + 2, fork,
					fork + rng.IntN(length-fork+1)}
			}
			s.add(time.Duration(rng.IntN(1000))*time.Millisecond,
				&simPeer{
					chain: other, latency: latency(),
					behavior: behavior(rng.IntN(int(numBehaviors))),
					badAt:    1 + rng.IntN(length+1),
				})
		}
		s.run()
		require.Equal(t, length, s.bestTip, "seed %d", seed)
		if t.Failed() {
			return
		}
	}
}

// TestStaysWithTheFastest checks that the nearest peer sends nearly everything, and
// that checks and requests overlap.
func TestStaysWithTheFastest(t *testing.T) {
	const messages = 1000
	c := chain{1, 0, messages * full}
	s := newSim(t, DefaultConfig(), 15*time.Millisecond)
	for i := range 10 {
		s.add(0, &simPeer{
			chain: c, latency: time.Duration(200-10*i) * time.Millisecond,
		})
	}

	// The best one comes late.
	near := s.add(5*time.Second, &simPeer{
		chain: c, latency: 20 * time.Millisecond,
	})
	took := s.run()
	require.Less(t, took, 5*time.Second+messages*21*time.Millisecond)
	total := 0
	for _, n := range s.requests {
		total += n
	}
	require.Greater(t, s.requests[near], messages*9/10)
	require.Less(t, total, messages+50)
}

// TestFastestGetsSlow checks that another peer takes over.
func TestFastestGetsSlow(t *testing.T) {
	c := chain{1, 0, 1000 * full}
	s := newSim(t, DefaultConfig(), 0)
	s.core.cfg.Fixed = true
	first := &simPeer{chain: c, latency: 10 * time.Millisecond}
	s.add(0, first)
	s.add(0, &simPeer{chain: c, latency: 50 * time.Millisecond})
	s.after(time.Second, func() Event {
		first.latency = 5 * time.Second
		return nil
	})
	took := s.run()
	require.Less(t, took, time.Minute)
}
