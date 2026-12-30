// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package blockfetch decides which peer to ask for which block when the
// headers of a chain are known and its blocks are not.
//
// The package is a pure core. Core.Step takes an event and the time at which it
// happened, and returns the effects that the caller must carry out. It starts no
// goroutines, reads no clock and does no I/O, so a whole download, with its
// slow, silent and lying peers, can be replayed from a list of events.
//
// Memory is bounded by flow control. The size of a block is unknown until it
// arrives, so blocks that turn out larger than expected can exceed the budget
// together, although each was requested within it. The core then holds what
// arrives, and the caller reads nothing more from that peer until the core has
// answered. The peer's other blocks wait on its side of the connection.
//
// The consumer of the blocks is assumed to accept them in any order. A slow
// peer therefore delays only the blocks it was asked for, and nothing that
// follows them in the chain.
package blockfetch

import (
	"cmp"
	"container/heap"
	"fmt"
	"slices"
	"time"
)

// PeerID names a connection. An ID must not be used again after PeerDown.
type PeerID int64

// Event is something that happened to the download.
type Event interface{ fetchEvent() }

// PeerUp adds a peer which has every block up to and including Best, or says
// that a known peer has more blocks than before.
type PeerUp struct {
	Peer PeerID
	Best int32
}

// PeerDown removes a peer.
type PeerDown struct{ Peer PeerID }

// Extended says that the header chain now ends at height Best. The header chain
// only grows. A caller that switches to another branch starts a new core.
type Extended struct{ Best int32 }

// Arrived says that a peer has sent the block with the given height. The caller
// has checked that the hash is that of the header at this height, which says
// nothing yet about the transactions.
//
// The core answers every arrival with exactly one Check or Drop, at once or in a
// later step. Until then the caller keeps the block and reads no other block
// from this peer. Nothing is answered after Fail.
type Arrived struct {
	Peer   PeerID
	Height int32
	Size   int
}

// Outcome is what the checks of a block have shown.
type Outcome int

const (
	// Valid says that the block has passed.
	Valid Outcome = iota

	// Altered says that the block isn't the one that its header commits to,
	// or that this is in doubt. That is the fault of the peer alone.
	Altered

	// Invalid says that the header commits to exactly this block, and that
	// it breaks a rule. No other peer can have a better one.
	Invalid
)

// Checked reports the outcome of a Check effect.
type Checked struct {
	Height  int32
	Outcome Outcome
}

// Released says that a block no longer occupies memory. Every block whose check
// has passed is released once. A failed block is released by the core.
type Released struct{ Size int }

// NotFound says that a peer doesn't have a block that it was asked for.
type NotFound struct {
	Peer   PeerID
	Height int32
}

// Tick only lets time pass. It is expected a few times per second.
type Tick struct{}

func (PeerUp) fetchEvent()   {}
func (PeerDown) fetchEvent() {}
func (Extended) fetchEvent() {}
func (Arrived) fetchEvent()  {}
func (Checked) fetchEvent()  {}
func (Released) fetchEvent() {}
func (NotFound) fetchEvent() {}
func (Tick) fetchEvent()     {}

// Effect is something that the caller must do.
type Effect interface{ fetchEffect() }

// Request asks a peer for blocks, in ascending order.
type Request struct {
	Peer    PeerID
	Heights []int32
}

// Check asks for the checks of a block that has arrived. The peer may send its
// next block.
type Check struct {
	Peer   PeerID
	Height int32
}

// Drop says that a block that has arrived is not wanted, because it is a
// duplicate or there is no memory for it. The peer may send its next block.
type Drop struct {
	Peer   PeerID
	Height int32
}

// Disconnect asks for the end of a connection. The core has already forgotten
// the peer, and ignores its PeerDown.
type Disconnect struct {
	Peer   PeerID
	Reason string
}

// Fail says that the header chain contains an invalid block. The core does
// nothing more after this.
type Fail struct{ Height int32 }

// Widen asks the caller to keep this many connections from now on.
type Widen struct{ Peers int }

func (Request) fetchEffect()    {}
func (Check) fetchEffect()      {}
func (Drop) fetchEffect()       {}
func (Disconnect) fetchEffect() {}
func (Fail) fetchEffect()       {}
func (Widen) fetchEffect()      {}

// maxOwners is the number of peers that a block may be requested from at once.
const maxOwners = 2

// Config holds the limits of a download.
type Config struct {
	// MaxBytes bounds the memory of the blocks between Check and Released,
	// whatever their sizes are. Only a block that is larger than this by
	// itself exceeds it, and is then the only one. On top of that comes at
	// most one block for each peer, which has arrived and waits for its
	// answer. Blocks are requested as long as they are expected to fit.
	MaxBytes int

	// MaxArrived bounds the memory of the blocks between Check and Released
	// more tightly than MaxBytes, which also has room for the blocks that
	// are still to come. A block that doesn't fit waits at its peer. Zero
	// means MaxBytes.
	MaxArrived int

	// MinWindow and MaxWindow bound the number of blocks that are in flight
	// from a single peer.
	MinWindow, MaxWindow int

	// Horizon is how long a peer should need for its blocks in flight.
	Horizon time.Duration

	// HedgeAfter is the age of a request from which on an otherwise idle
	// peer may be asked for the same block.
	HedgeAfter time.Duration

	// StallAfter is how long a peer may send nothing before its blocks are
	// also requested elsewhere, and DropAfter before it is disconnected.
	StallAfter, DropAfter time.Duration

	// Crowd is the number of connections that the caller keeps. Slow peers
	// are replaced, up to a quarter of the crowd at once, unless as many
	// connections are free for better ones already. Zero means that slow
	// peers stay, for callers who have no others.
	Crowd int

	// The crowd grows up to MaxCrowd while this node keeps up with its
	// peers and each of them delivers at least WidenAt per second on
	// average, counted like Arrived.Size. More connections then add to the
	// speed. On a slower line they would only share it, and each block
	// would take longer, so the crowd stays as it is.
	MaxCrowd, WidenAt int

	// ReviewEvery is how often the peers are compared with each other.
	ReviewEvery time.Duration
}

// DefaultConfig returns the limits that suit a node with a fast connection.
func DefaultConfig() Config {
	return Config{
		MaxBytes:  512 << 20,
		MinWindow: 2,
		MaxWindow: 512,

		// All peers share the memory, so blocks that a slow one is asked
		// for too early are missing in the window of a fast one.
		Horizon:    500 * time.Millisecond,
		HedgeAfter: 2 * time.Second,
		StallAfter: 5 * time.Second,
		DropAfter:  20 * time.Second,

		// Most peers are slow, and the download is over in half an hour
		// on a fast line. So it has to find the fast ones early.
		ReviewEvery: 10 * time.Second,

		// With blocks that take up a bit over twice their size, this
		// is about 11 MB/s from each peer, so 24 peers need a line of
		// 2.2 Gbit/s before there are more of them.
		WidenAt: 25_000_000,
	}
}

// peer is what the core knows about a connection.
type peer struct {
	id   PeerID
	best int32

	// inFlight holds the heights that were requested and have not arrived.
	inFlight map[int32]struct{}

	// window is the number of blocks that may be in flight.
	window int

	// progress is the time of the last arrival, or of the first request
	// after a time without any.
	progress time.Time

	// stalled is set while the peer has sent nothing for StallAfter.
	stalled bool

	// held is set while a block of the peer waits for memory. The peer
	// can't send anything then, which isn't its fault.
	held bool

	// measured is the start of the current measurement, and arrived the
	// number of blocks since then.
	measured time.Time
	arrived  int

	// since is when the peer came, and useful the size of its blocks that
	// were wanted in the current review period.
	since  time.Time
	useful int
}

// request is a height that is in flight from at least one peer.
type request struct {
	owners []PeerID
	asked  time.Time
}

// Core is the state of a download. The zero value is not usable, see New.
//
// A height is in exactly one of these places, or in flight and also in todo when
// all of its peers have stalled:
//
//   - at or above next: never requested
//   - in todo: must be requested again
//   - in flight: requested
//   - in held: arrived, waits for memory
//   - in checking: arrived, not yet checked
//   - in have: done
type Core struct {
	cfg  Config
	best int32
	next int32

	peers    map[PeerID]*peer
	order    []PeerID
	requests map[int32]*request
	todo     heightSet
	checking map[int32]arrival
	have     bitmap
	numHave  int

	// lowest is a height below which everything is done.
	lowest int32

	// held is the queue of blocks that wait for memory, at most one from
	// each peer, and heldBytes their size.
	held      []arrival
	heldBytes int

	// buffered is the number of bytes that were handed out in Check and not
	// yet released, and estimate the expected size of a block in flight.
	buffered int
	estimate int

	// reviewed is the start of the current review period, ticks the number
	// of ticks in it, and fullTicks how many of these found that more than
	// half of the memory was taken by blocks that had arrived.
	reviewed         time.Time
	ticks, fullTicks int

	// crowd starts as Config.Crowd, and only grows.
	crowd int

	failed bool
}

type arrival struct {
	peer   PeerID
	height int32
	size   int
}

// New returns a core which downloads all blocks from height first on.
func New(cfg Config, first int32) *Core {
	return &Core{
		cfg:      cfg,
		crowd:    cfg.Crowd,
		best:     first - 1,
		next:     first,
		lowest:   first,
		peers:    make(map[PeerID]*peer),
		requests: make(map[int32]*request),
		todo:     heightSet{in: make(map[int32]struct{})},
		checking: make(map[int32]arrival),
		have:     bitmap{first: first},

		// Assume large blocks until some have been seen.
		estimate: 1 << 18,
	}
}

// MarkHave records a block that the caller already has. It must be called
// before the first event.
func (c *Core) MarkHave(height int32) {
	if !c.have.get(height) {
		c.have.set(height)
		c.numHave++
	}
}

// NumHave returns the number of blocks that are done.
func (c *Core) NumHave() int { return c.numHave }

// Done returns whether all blocks up to the end of the header chain are done.
func (c *Core) Done() bool {
	return c.numHave == int(c.best-c.have.first)+1
}

// Buffered returns the number of bytes that were handed out and not released.
func (c *Core) Buffered() int { return c.buffered }

// Step applies an event and returns its effects, which must be carried out in
// order. Events that refer to unknown peers are ignored, because a peer can be
// dropped while its last events are still on their way.
func (c *Core) Step(now time.Time, event Event) []Effect {
	if c.failed {
		return nil
	}

	var effects []Effect
	switch e := event.(type) {
	case PeerUp:
		if p, ok := c.peers[e.Peer]; ok {
			p.best = max(p.best, e.Best)
			break
		}
		c.peers[e.Peer] = &peer{
			id:       e.Peer,
			best:     e.Best,
			inFlight: make(map[int32]struct{}),
			window: min(
				max(c.cfg.MinWindow, 16), c.cfg.MaxWindow,
			),
			progress: now,
			measured: now,
			since:    now,
		}
		c.order = append(c.order, e.Peer)

	case PeerDown:
		effects, _ = c.forget(e.Peer)

	case Extended:
		c.best = max(c.best, e.Best)

	case Arrived:
		effects = c.arrived(now, e)

	case Checked:
		effects = c.checked(e)

	case Released:
		c.buffered -= e.Size

	case NotFound:
		if p, ok := c.peers[e.Peer]; ok {
			if _, ok := p.inFlight[e.Height]; ok {
				effects = c.drop(e.Peer, "block not found")
			}
		}

	case Tick:
		effects = c.tick(now)
	}
	if c.failed {
		return effects
	}
	effects = append(effects, c.admit(now)...)

	return append(effects, c.assign(now)...)
}

// arrived handles a block. A block is welcome no matter who sends it, or
// whether the request was given up, as long as there is memory for it. It goes
// into the queue, from where admit takes it.
func (c *Core) arrived(now time.Time, e Arrived) []Effect {
	drop := []Effect{Drop{e.Peer, e.Height}}
	p, connected := c.peers[e.Peer]
	if connected && p.held {
		// The caller should not have read this. The peer still owes the
		// block, so it is requested again in the end.
		return drop
	}
	if connected {
		if _, ok := p.inFlight[e.Height]; ok {
			delete(p.inFlight, e.Height)
			p.progress = now
			p.arrived++
			c.resume(p)

			// Probe for more bandwidth as long as the window is
			// what limits the peer.
			if len(p.inFlight) >= p.window/2 {
				p.window = min(p.window+1, c.cfg.MaxWindow)
			}
		}
	}

	// Follow larger blocks at once and smaller ones slowly, because a guess
	// that is too low costs memory.
	if e.Size > c.estimate {
		c.estimate = e.Size
	} else {
		c.estimate -= (c.estimate - e.Size) / 64
	}

	_, checking := c.checking[e.Height]
	known := e.Height >= c.have.first && e.Height <= c.best
	if !known || checking || c.have.get(e.Height) || c.holds(e.Height) {
		return drop
	}

	// Without a request there is no memory set aside for the block, and
	// peers must not be able to fill it with blocks nobody asked for.
	if c.requests[e.Height] == nil && !c.fits(e.Size) {
		return drop
	}

	// Only a peer that is connected can wait, and have its block held.
	// Otherwise, peers could fill the memory by coming back again and again.
	waits := len(c.held) > 0 || !c.admits(e.Size)
	if waits && !connected {
		return drop
	}

	// Another owner keeps the height in flight, because its block is still
	// on the way and will use its bandwidth.
	delete(c.requests, e.Height)
	c.todo.remove(e.Height)
	if e.Height >= c.next {
		// Nobody was asked for this block yet. Everything skipped has
		// to be requested explicitly from now on.
		for h := c.next; h < e.Height; h++ {
			c.retry(h)
		}
		c.next = e.Height + 1
	}
	c.held = append(c.held, arrival{e.Peer, e.Height, e.Size})
	c.heldBytes += e.Size
	if connected {
		p.held = true
		p.useful += e.Size
	}

	return nil
}

// admit passes on the blocks for which there is memory now, in the order of
// their arrival, so that small blocks can't keep a large one waiting.
func (c *Core) admit(now time.Time) []Effect {
	var effects []Effect
	for len(c.held) > 0 && c.admits(c.held[0].size) {
		a := c.held[0]
		c.held = c.held[1:]
		c.heldBytes -= a.size
		c.checking[a.height] = a
		c.buffered += a.size
		if p, ok := c.peers[a.peer]; ok {
			p.held = false
			p.progress = now
		}
		effects = append(effects, Check{a.peer, a.height})
	}

	return effects
}

// admits returns whether a block that has arrived may be passed on. Requests
// don't count here. Their blocks may be stuck behind this one, and so the memory
// that is set aside for them would never become free.
func (c *Core) admits(size int) bool {
	return c.buffered == 0 || c.buffered+size <= c.arrivedBound()
}

// arrivedBound returns the most memory for blocks between Check and Released.
func (c *Core) arrivedBound() int {
	if c.cfg.MaxArrived > 0 {
		return min(c.cfg.MaxArrived, c.cfg.MaxBytes)
	}

	return c.cfg.MaxBytes
}

// holds returns whether the block at a height waits for memory.
func (c *Core) holds(height int32) bool {
	return slices.ContainsFunc(c.held, func(a arrival) bool {
		return a.height == height
	})
}

// resume clears the stall of a peer, whose blocks need no other peer now.
func (c *Core) resume(p *peer) {
	if !p.stalled {
		return
	}
	p.stalled = false
	for height := range p.inFlight {
		if r := c.requests[height]; r != nil &&
			slices.Contains(r.owners, p.id) {

			c.todo.remove(height)
		}
	}
}

// checked records the outcome of the checks of a block.
func (c *Core) checked(e Checked) []Effect {
	a, ok := c.checking[e.Height]
	if !ok {
		return nil
	}
	delete(c.checking, e.Height)
	if e.Outcome == Valid {
		c.have.set(e.Height)
		c.numHave++
		return nil
	}

	c.buffered -= a.size
	c.retry(e.Height)
	effects := c.drop(a.peer, "invalid block")
	if e.Outcome == Invalid {
		c.failed = true
		effects = append(effects, Fail{e.Height})
	}

	return effects
}

// tick measures the peers and deals with the ones that send nothing.
func (c *Core) tick(now time.Time) []Effect {
	for c.have.get(c.lowest) {
		c.lowest++
	}
	var effects []Effect
	for _, id := range slices.Clone(c.order) {
		p := c.peers[id]

		// A peer without any block that is still missing would take the
		// place of a better one until the end. It is never silent,
		// because it is never asked.
		if p.best < c.lowest && c.lowest <= c.best {
			effects = append(effects, c.drop(id, "chain too short")...)
			continue
		}
		if len(p.inFlight) == 0 || p.held {
			p.progress = now
			p.measured, p.arrived = now, 0
			continue
		}

		silent := now.Sub(p.progress)
		if silent >= c.cfg.DropAfter {
			effects = append(effects, c.drop(id, "stalled")...)
			continue
		}
		if silent >= c.cfg.StallAfter && !p.stalled {
			p.stalled = true
			p.window = c.cfg.MinWindow
			for h := range p.inFlight {
				// A block that has already come from
				// elsewhere has no request.
				if c.requests[h] != nil && c.allStalled(h) {
					c.todo.add(h)
				}
			}
		}

		// Cut the window to what the peer delivers within the horizon.
		elapsed := now.Sub(p.measured)
		if elapsed < time.Second {
			continue
		}
		limit := int(int64(p.arrived) * int64(c.cfg.Horizon) /
			int64(elapsed))
		p.window = max(min(p.window, 2*limit), c.cfg.MinWindow)
		p.measured, p.arrived = now, 0
	}

	return append(effects, c.review(now)...)
}

// review disconnects the slowest peers that deliver less than half of the average, so
// that the caller can try other nodes in their place. Peers differ so much in speed
// that a random one is likely to be better. Over time, the fast ones remain.
//
// The download still ends if this hits the only honest peer. Others must have sent
// wanted blocks meanwhile, which can only happen as often as there are blocks, and
// the caller finds an honest node again. See formal/tla/blockfetch.
func (c *Core) review(now time.Time) []Effect {
	if c.reviewed.IsZero() {
		c.reviewed = now
	}
	c.ticks++
	if 2*(c.buffered+c.heldBytes) > c.arrivedBound() {
		c.fullTicks++
	}
	if now.Sub(c.reviewed) < c.cfg.ReviewEvery {
		return nil
	}

	period := now.Sub(c.reviewed)

	// The speeds say little if this node was the one that was slow, or if
	// there is nothing left to ask for.
	fair := 2*c.fullTicks < c.ticks && c.next <= c.best
	type rate struct {
		id     PeerID
		useful int
	}
	var (
		rates []rate
		sum   int
	)
	for _, id := range c.order {
		p := c.peers[id]
		if !p.since.After(c.reviewed) {
			rates = append(rates, rate{id, p.useful})
			sum += p.useful
		}
		p.useful = 0
	}
	c.reviewed, c.ticks, c.fullTicks = now, 0, 0

	if !fair || c.crowd == 0 {
		return nil
	}
	batch := max(c.crowd/4, 1)
	if len(c.peers) <= c.crowd-batch {
		return nil
	}
	slices.SortStableFunc(rates, func(a, b rate) int {
		return cmp.Compare(a.useful, b.useful)
	})
	var effects []Effect
	for _, r := range rates[:min(batch, len(rates))] {
		if 2*r.useful*len(rates) >= sum {
			break
		}
		effects = append(
			effects, c.drop(r.id, "slower than the others")...,
		)
	}

	// Widen only after the connections that are wanted so far have had
	// their turn, which the check above sees to.
	average := float64(sum) / period.Seconds() / float64(max(len(rates), 1))
	if c.crowd < c.cfg.MaxCrowd && average >= float64(c.cfg.WidenAt) {
		c.crowd = min(c.crowd+batch, c.cfg.MaxCrowd)
		effects = append(effects, Widen{c.crowd})
	}

	return effects
}

// allStalled returns whether no peer that was asked for a height is sending.
func (c *Core) allStalled(height int32) bool {
	for _, id := range c.requests[height].owners {
		if !c.peers[id].stalled {
			return false
		}
	}

	return true
}

// assign hands out work to every peer with room in its window.
func (c *Core) assign(now time.Time) []Effect {
	var effects []Effect
	for _, id := range c.order {
		p := c.peers[id]

		// Refill once half of the window is free, so that requests stay
		// contiguous and few.
		if p.stalled || len(p.inFlight) > p.window/2 {
			continue
		}

		var heights []int32
		for len(p.inFlight) < p.window {
			height, ok := c.pick(p, now)
			if !ok || !c.affordable(height) {
				break
			}
			if len(p.inFlight) == 0 {
				p.progress = now
			}
			c.request(p, height, now)
			heights = append(heights, height)
		}
		if len(heights) > 0 {
			slices.Sort(heights)
			effects = append(effects, Request{id, heights})
		}
	}

	// Start with another peer next time, so that the first one isn't always
	// the one served when memory is short.
	if len(effects) > 0 {
		c.order = append(c.order[1:], c.order[0])
	}

	return effects
}

// affordable returns whether there is memory for the block at a height. A block
// that is in flight already has its share. Without this rule, peers that have
// stalled could hold all of the memory and with it the requests that are meant
// to replace theirs.
func (c *Core) affordable(height int32) bool {
	if c.requests[height] != nil {
		return true
	}

	return c.fits(c.estimate)
}

// fits returns whether there is memory for one more block of the given size.
func (c *Core) fits(size int) bool {
	used := c.buffered + c.heldBytes + len(c.requests)*c.estimate

	return used == 0 || used+size <= c.cfg.MaxBytes
}

// pick chooses the next height for a peer: first what was requested without
// success, then what was never requested, and in the end what another peer has
// been asked for some time ago.
func (c *Core) pick(p *peer, now time.Time) (int32, bool) {
	if height, ok := c.todo.min(); ok {
		if height > p.best {
			return 0, false
		}
		if _, ok := p.inFlight[height]; !ok {
			return height, true
		}
		return 0, false
	}
	for c.next <= c.best && c.have.get(c.next) {
		c.next++
	}
	if c.next <= c.best {
		return c.next, c.next <= p.best
	}

	// While memory is short, blocks are late because of this node, and more
	// copies of them would only make it worse.
	if len(c.held) > 0 {
		return 0, false
	}

	// Few heights are left at this point, because the windows of all peers
	// together bound them.
	var (
		lowest int32
		found  bool
	)
	for height, r := range c.requests {
		if len(r.owners) >= maxOwners || r.owners[0] == p.id ||
			height > p.best ||
			now.Sub(r.asked) < c.cfg.HedgeAfter {

			continue
		}
		if !found || height < lowest {
			lowest, found = height, true
		}
	}

	return lowest, found
}

// request records that a peer is being asked for a height.
func (c *Core) request(p *peer, height int32, now time.Time) {
	c.todo.remove(height)
	if height == c.next {
		c.next++
	}

	r := c.requests[height]
	if r == nil {
		r = &request{}
		c.requests[height] = r
	}
	if len(r.owners) == maxOwners {
		// Every owner has stalled. Give up on the oldest one, whose
		// block remains welcome if it does arrive. The peer still owes
		// it, because a stall ends with a block or with the connection.
		r.owners = r.owners[1:]
	}
	r.owners = append(r.owners, p.id)
	r.asked = now
	p.inFlight[height] = struct{}{}
}

// retry puts a height back that nobody is asked for.
func (c *Core) retry(height int32) {
	if !c.have.get(height) {
		c.todo.add(height)
	}
}

// drop forgets a peer and asks for its disconnection.
func (c *Core) drop(id PeerID, reason string) []Effect {
	effects, ok := c.forget(id)
	if !ok {
		return nil
	}

	return append(effects, Disconnect{id, reason})
}

// forget removes a peer and puts its requests back. A block of the peer that
// waits for memory is dropped, and has to be requested again. It returns whether
// the peer was known.
func (c *Core) forget(id PeerID) ([]Effect, bool) {
	p, ok := c.peers[id]
	if !ok {
		return nil, false
	}
	delete(c.peers, id)
	c.order = slices.DeleteFunc(c.order, func(o PeerID) bool {
		return o == id
	})

	for height := range p.inFlight {
		r := c.requests[height]
		if r == nil {
			continue
		}
		r.owners = slices.DeleteFunc(r.owners, func(o PeerID) bool {
			return o == id
		})
		switch {
		case len(r.owners) == 0:
			delete(c.requests, height)
			c.retry(height)

		case c.allStalled(height):
			c.todo.add(height)
		}
	}
	if !p.held {
		return nil, true
	}

	i := slices.IndexFunc(c.held, func(a arrival) bool {
		return a.peer == id
	})
	a := c.held[i]
	c.held = slices.Delete(c.held, i, i+1)
	c.heldBytes -= a.size
	c.retry(a.height)

	return []Effect{Drop{id, a.height}}, true
}

// Verify returns an error if the state contradicts itself. It is meant for
// tests, and takes time linear in the length of the chain.
func (c *Core) Verify() error {
	for id, p := range c.peers {
		if len(p.inFlight) > c.cfg.MaxWindow {
			return fmt.Errorf("peer %d is over its window", id)
		}
		if p.stalled && len(p.inFlight) == 0 {
			return fmt.Errorf("peer %d has stalled for good", id)
		}
	}
	waiting, heldBytes := make(map[PeerID]bool), 0
	for _, a := range c.held {
		p, ok := c.peers[a.peer]
		if !ok || !p.held || waiting[a.peer] {
			return fmt.Errorf("height %d is held for peer %d", a.height,
				a.peer)
		}
		waiting[a.peer] = true
		heldBytes += a.size
	}
	for id, p := range c.peers {
		if p.held != waiting[id] {
			return fmt.Errorf("peer %d waits for nothing", id)
		}
	}
	if heldBytes != c.heldBytes {
		return fmt.Errorf("%d bytes held, %d recorded", heldBytes,
			c.heldBytes)
	}
	if len(c.held) > 0 && c.admits(c.held[0].size) {
		return fmt.Errorf("height %d waits without need",
			c.held[0].height)
	}
	if len(c.order) != len(c.peers) {
		return fmt.Errorf("%d peers in order of %d", len(c.order),
			len(c.peers))
	}

	if c.lowest > c.best+1 {
		return fmt.Errorf("height %d is said to be done", c.best+1)
	}
	numHave := 0
	for h := c.have.first; h <= c.best; h++ {
		var places []string
		add := func(name string, in bool) {
			if in {
				places = append(places, name)
			}
		}
		_, checking := c.checking[h]
		_, todo := c.todo.in[h]
		r, inFlight := c.requests[h]
		add("have", c.have.get(h))
		add("checking", checking)
		add("held", c.holds(h))
		add("inFlight", inFlight)
		add("todo", todo && !inFlight)
		add("new", h >= c.next && !c.have.get(h))
		if len(places) != 1 {
			return fmt.Errorf("height %d is in %v", h, places)
		}
		if c.have.get(h) {
			numHave++
		} else if h < c.lowest {
			return fmt.Errorf("height %d is said to be done", h)
		}
		if !inFlight {
			continue
		}

		if len(r.owners) == 0 || len(r.owners) > maxOwners {
			return fmt.Errorf("height %d has %d owners", h,
				len(r.owners))
		}
		for _, id := range r.owners {
			p, ok := c.peers[id]
			if !ok {
				return fmt.Errorf("height %d is owned by lost "+
					"peer %d", h, id)
			}
			if _, ok := p.inFlight[h]; !ok {
				return fmt.Errorf("height %d is not in flight "+
					"from its owner %d", h, id)
			}
		}
		if len(r.owners) == 2 && r.owners[0] == r.owners[1] {
			return fmt.Errorf("height %d is owned twice by %d", h,
				r.owners[0])
		}
		if c.allStalled(h) != todo {
			return fmt.Errorf("height %d: all owners stalled is "+
				"%v, to do is %v", h, !todo, todo)
		}
	}
	if numHave != c.numHave {
		return fmt.Errorf("%d blocks counted, %d recorded", numHave,
			c.numHave)
	}

	return nil
}

// heightSet is a set of heights with fast access to the lowest one.
type heightSet struct {
	in   map[int32]struct{}
	heap heightHeap
}

func (s *heightSet) add(height int32) {
	if _, ok := s.in[height]; ok {
		return
	}
	s.in[height] = struct{}{}
	heap.Push(&s.heap, height)
}

// remove leaves the height in the heap, where min skips it.
func (s *heightSet) remove(height int32) { delete(s.in, height) }

func (s *heightSet) min() (int32, bool) {
	for len(s.heap) > 0 {
		if _, ok := s.in[s.heap[0]]; ok {
			return s.heap[0], true
		}
		heap.Pop(&s.heap)
	}

	return 0, false
}

type heightHeap []int32

func (h heightHeap) Len() int           { return len(h) }
func (h heightHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h heightHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *heightHeap) Push(x any)        { *h = append(*h, x.(int32)) }
func (h *heightHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]

	return x
}

// bitmap is a set of heights that grows upwards from first.
type bitmap struct {
	first int32
	words []uint64
}

func (b *bitmap) get(height int32) bool {
	i := int(height - b.first)
	return i >= 0 && i/64 < len(b.words) && b.words[i/64]>>(i%64)&1 == 1
}

func (b *bitmap) set(height int32) {
	i := int(height - b.first)
	for i/64 >= len(b.words) {
		b.words = append(b.words, 0)
	}
	b.words[i/64] |= 1 << (i % 64)
}
