// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package headerfetch decides which peer to ask for the headers of the chain.
//
// A peer sends 2000 headers per request, and only the last one tells what to ask for
// next. So a download takes one round trip for every 2000 headers, and the distance of
// the peer sets its speed. The package therefore measures every peer with the headers
// that are needed anyway, and then stays with the fastest. It asks for the next headers
// as soon as some arrive, while these are still being checked.
//
// At the end of the chain, it asks all peers whether they know more. The caller's checks
// decide which chain is the best. A fast peer can waste time, but it can't hide a
// better chain that another peer has.
//
// The package is a pure core like blockfetch. Core.Step takes an event and the time at
// which it happened, and returns the effects that the caller must carry out.
package headerfetch

import (
	"slices"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// PeerID names a connection. An ID must not be used again after PeerDown.
type PeerID int64

// Event is something that happened.
type Event interface{ headerEvent() }

// PeerUp adds a peer.
type PeerUp struct{ Peer PeerID }

// PeerDown removes a peer.
type PeerDown struct{ Peer PeerID }

// Arrived says that a peer has sent headers. The caller has made sure that each one
// follows the one before it. The core answers with a Check at once, or doesn't want the
// headers.
type Arrived struct {
	Peer  PeerID
	Count int

	// Parent is the block before the first header, and Last the last header.
	// They mean nothing if Count is zero.
	Parent, Last chainhash.Hash
}

// Checked is the result of a Check. There must be one for each, in the same order.
type Checked struct {
	Check Check

	// Valid says that no header was wrong, and Better that the best header chain
	// has grown or changed.
	Valid, Better bool
}

// Tick only lets time pass. It is expected a few times per second.
type Tick struct{}

func (PeerUp) headerEvent()   {}
func (PeerDown) headerEvent() {}
func (Arrived) headerEvent()  {}
func (Checked) headerEvent()  {}
func (Tick) headerEvent()     {}

// Effect is something that the caller must do.
type Effect interface{ headerEffect() }

// Request asks a peer for the headers after a block. With the zero hash, that is the
// tip of the best header chain. The peer may not know the block, so the locator must
// also name earlier ones.
type Request struct {
	Peer  PeerID
	After chainhash.Hash
}

// Check asks for the checks of the headers that have just arrived.
type Check struct {
	Peer  PeerID
	Count int
	Last  chainhash.Hash

	// round is the value of Core.round at the time of the arrival.
	round int
}

// Disconnect asks for the end of a connection. The core has already forgotten the peer,
// and ignores its PeerDown.
type Disconnect struct {
	Peer   PeerID
	Reason string
}

// Done says that enough peers know no better chain. The core does nothing more.
type Done struct{}

func (Request) headerEffect()    {}
func (Check) headerEffect()      {}
func (Disconnect) headerEffect() {}
func (Done) headerEffect()       {}

// Config holds the limits.
type Config struct {
	// Want is the number of peers that must know nothing better at the end. With
	// Fixed, all connected peers are enough, because there may be no others.
	Want  int
	Fixed bool

	// MaxBehind is the number of full messages that each peer may send of chains
	// that aren't better, or not yet. A better chain may have left the best one
	// long ago, and then it takes some messages until that shows.
	MaxBehind int

	// MaxChecks is the number of messages that may wait for their checks.
	MaxChecks int

	// Trials is how often each peer is measured before it counts as slow. The
	// first answer takes longer, because TCP starts slowly.
	Trials int

	// HedgeAfter is the least age of a request from which on another peer is asked
	// for the same headers.
	HedgeAfter time.Duration

	// DropAfter is how long a peer may take to answer.
	DropAfter time.Duration

	// At the end, peers that haven't answered are awaited for Settle if there are
	// enough others, and for GiveUp if at least one has answered.
	Settle, GiveUp time.Duration
}

// DefaultConfig returns the usual limits.
func DefaultConfig() Config {
	return Config{
		Want: 3, MaxBehind: 50, MaxChecks: 4, Trials: 3,
		HedgeAfter: time.Second, DropAfter: 20 * time.Second,
		Settle: 3 * time.Second, GiveUp: 30 * time.Second,
	}
}

type peer struct {
	id PeerID

	// asked is the time of the open request, or zero, and after its block.
	asked time.Time
	after chainhash.Hash
	round int

	// took is how long the peer needs for a full message, after some answers.
	took    time.Duration
	answers int

	// stray is set if the peer doesn't have the headers that the others send. It
	// gets another chance when the others have no more.
	stray bool

	// branch is the last header of a chain that isn't better yet, or zero, and
	// behind the number of messages of such chains. The peer goes on from there
	// at the end of the download.
	branch chainhash.Hash
	behind int

	// finished is set when the peer has no better chain.
	finished bool
}

// Core is the state of a download. See New.
type Core struct {
	cfg   Config
	peers map[PeerID]*peer
	order []PeerID

	// head is the last header that has arrived, or zero for the best valid one.
	// round grows whenever the download goes back to that, so that the results of
	// earlier checks can be told apart.
	head  chainhash.Hash
	round int

	// checks is the number of messages that wait for their checks.
	checks int

	// settling is the time at which a peer had nothing more to send, or of the
	// last headers of a chain that isn't better yet. It is zero before the end.
	settling time.Time

	done bool
}

// New returns a core without peers.
func New(cfg Config) *Core {
	return &Core{cfg: cfg, peers: make(map[PeerID]*peer)}
}

// Fastest returns the peer with the shortest time per message, and that time. It
// returns zeros if no peer has sent a full message.
func (c *Core) Fastest() (PeerID, time.Duration) {
	var best *peer
	for _, id := range c.order {
		p := c.peers[id]
		if p.answers > 0 && (best == nil || p.took < best.took) {
			best = p
		}
	}
	if best == nil {
		return 0, 0
	}

	return best.id, best.took
}

// Step applies an event and returns its effects, which must be carried out in order.
// Events of unknown peers are ignored.
func (c *Core) Step(now time.Time, event Event) []Effect {
	if c.done {
		return nil
	}
	var effects []Effect
	switch e := event.(type) {
	case PeerUp:
		if c.peers[e.Peer] == nil {
			c.peers[e.Peer] = &peer{id: e.Peer}
			c.order = append(c.order, e.Peer)
		}

	case PeerDown:
		c.forget(e.Peer)

	case Arrived:
		effects = c.arrived(now, e)

	case Checked:
		effects = c.checked(now, e)

	case Tick:
		for _, id := range slices.Clone(c.order) {
			p := c.peers[id]
			if !p.asked.IsZero() &&
				now.Sub(p.asked) >= c.cfg.DropAfter {

				effects = append(effects, c.drop(id, "timeout"))
			}
		}
	}
	if c.finished(now) {
		c.done = true
		return append(effects, Done{})
	}

	return append(effects, c.assign(now)...)
}

func (c *Core) forget(id PeerID) {
	delete(c.peers, id)
	c.order = slices.DeleteFunc(c.order, func(other PeerID) bool {
		return other == id
	})
}

func (c *Core) drop(id PeerID, reason string) Effect {
	c.forget(id)
	return Disconnect{id, reason}
}

// arrived measures the peer and takes the headers if they are the next ones.
func (c *Core) arrived(now time.Time, e Arrived) []Effect {
	p := c.peers[e.Peer]
	if p == nil || p.asked.IsZero() {
		return nil
	}
	took := now.Sub(p.asked)
	p.asked = time.Time{}
	full := e.Count >= wire.MaxBlockHeadersPerMsg
	switch {
	case !full:
	case p.answers == 0:
		p.took = took
	case p.answers < c.cfg.Trials:
		p.took = min(p.took, took)
	default:
		p.took = (3*p.took + took) / 4
	}
	if full {
		p.answers++
	}

	// Somebody else was faster.
	if p.round != c.round || p.after != c.next(p) {
		return nil
	}

	// Without a head, the peer was asked for whatever is better than the best
	// chain, and what it sends may start anywhere.
	if e.Count > 0 && p.after != (chainhash.Hash{}) && e.Parent != p.after {
		if p.branch == (chainhash.Hash{}) {
			p.stray = true
			return nil
		}

		// The peer has left its branch, so that starts again.
		p.branch = chainhash.Hash{}
	}

	// At the end, everybody is asked for the same, and all answers count.
	if full && c.settling.IsZero() {
		c.head = e.Last
	}
	if !full && c.settling.IsZero() {
		// The other peers are only asked once these headers are checked.
		c.settle(now)
	}
	if e.Count == 0 {
		p.finished = true
		return nil
	}
	c.checks++

	return []Effect{Check{
		Peer: e.Peer, Count: e.Count, Last: e.Last, round: c.round,
	}}
}

// next returns the block after which a peer is asked for headers.
func (c *Core) next(p *peer) chainhash.Hash {
	if p.branch != (chainhash.Hash{}) {
		return p.branch
	}

	return c.head
}

// settle starts the end of the download, at which all peers are asked for what comes
// after the best header.
func (c *Core) settle(now time.Time) {
	c.settling = now
	c.head = chainhash.Hash{}
	for _, p := range c.peers {
		p.stray = false
	}
}

// restart goes back to the best valid header.
func (c *Core) restart() {
	c.round++
	c.settling = time.Time{}
	c.head = chainhash.Hash{}
	for _, p := range c.peers {
		p.stray = false
	}
}

func (c *Core) checked(now time.Time, e Checked) []Effect {
	c.checks--

	// What was asked for after a bad header isn't the fault of its sender.
	if e.Check.round != c.round {
		return nil
	}
	p := c.peers[e.Check.Peer]
	if !e.Valid {
		c.restart()
		if p == nil {
			return nil
		}

		return []Effect{c.drop(p.id, "invalid headers")}
	}
	switch full := e.Check.Count >= wire.MaxBlockHeadersPerMsg; {
	case !full:
		if p != nil {
			p.finished = true
		}

	// This peer knows more after all, and the others may follow it.
	case e.Better && !c.settling.IsZero():
		c.restart()
		if p != nil {
			p.branch = chainhash.Hash{}
		}

	// The peer has another chain, which isn't better, or not yet.
	case !e.Better:
		if p != nil {
			p.behind++
			p.branch = e.Check.Last
			p.finished = p.behind >= c.cfg.MaxBehind
		}
		if c.settling.IsZero() {
			c.round++
			c.settle(now)
		}

		// The others wait for a peer that goes on.
		c.settling = now
	}

	return nil
}

// finished returns whether enough peers have nothing better.
func (c *Core) finished(now time.Time) bool {
	if c.settling.IsZero() || c.checks > 0 {
		return false
	}
	agreed, waiting := 0, 0
	for _, p := range c.peers {
		if p.finished {
			agreed++
		} else {
			waiting++
		}
	}
	age := now.Sub(c.settling)
	switch {
	case agreed == 0:
		return false
	case agreed >= c.cfg.Want, c.cfg.Fixed:
		return waiting == 0 || age >= c.cfg.Settle
	default:
		return age >= c.cfg.GiveUp
	}
}

// assign asks peers for headers.
func (c *Core) assign(now time.Time) []Effect {
	if c.checks >= c.cfg.MaxChecks {
		return nil
	}

	// The tip is only known when all headers are checked.
	if c.head == (chainhash.Hash{}) && c.checks > 0 {
		return nil
	}
	var (
		effects []Effect
		best    *peer
		newest  = c.cfg.DropAfter
		open    int
		useful  int
	)
	ask := func(p *peer) {
		p.asked, p.after, p.round = now, c.next(p), c.round
		effects = append(effects, Request{p.id, p.after})
	}
	for _, id := range c.order {
		p := c.peers[id]
		if p.finished || p.stray ||
			p.branch != (chainhash.Hash{}) && c.settling.IsZero() {

			continue
		}
		useful++
		if !p.asked.IsZero() {
			if p.after == c.next(p) && p.round == c.round {
				open++
				newest = min(newest, now.Sub(p.asked))
			}
			continue
		}

		// At the end, all peers have a say. Before, each has some trials.
		if !c.settling.IsZero() || p.answers < c.cfg.Trials {
			ask(p)
			open++
			continue
		}
		if best == nil || p.took < best.took {
			best = p
		}
	}

	// Nobody follows the headers that have arrived last. That may change when
	// they are checked.
	if useful == 0 {
		if len(c.peers) > 0 && c.checks == 0 && c.settling.IsZero() {
			c.settle(now)
			return c.assign(now)
		}

		return nil
	}

	// Trials don't count here, because they may be slow.
	if best == nil || !c.settling.IsZero() {
		return effects
	}
	_, fastest := c.Fastest()
	patience := max(c.cfg.HedgeAfter, 4*fastest)
	if open == 0 || best.took <= fastest || newest >= patience {
		ask(best)
	}

	return effects
}
