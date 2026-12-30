// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockfetch

import (
	"container/heap"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// behavior is how a simulated peer answers requests.
type behavior int

const (
	honest behavior = iota
	silent
	corrupt
	pruned
	leaving
	short
	numBehaviors
)

// simPeer is a peer of the simulation. It serves its requests one after the
// other.
type simPeer struct {
	id       PeerID
	behavior behavior
	latency  time.Duration
	perBlock time.Duration
	free     time.Duration
	served   int
	gone     bool

	// waiting is set from an arrival until its answer. What the peer sends
	// meanwhile is in unread.
	waiting bool
	unread  []Event
}

// scheduled is an event of the simulation that is yet to happen.
type scheduled struct {
	at    time.Duration
	seq   int
	event func() []Event
}

type schedule []scheduled

func (s schedule) Len() int { return len(s) }
func (s schedule) Less(i, j int) bool {
	if s[i].at != s[j].at {
		return s[i].at < s[j].at
	}
	return s[i].seq < s[j].seq
}
func (s schedule) Swap(i, j int) { s[i], s[j] = s[j], s[i] }
func (s *schedule) Push(x any)   { *s = append(*s, x.(scheduled)) }
func (s *schedule) Pop() any {
	old := *s
	x := old[len(old)-1]
	*s = old[:len(old)-1]

	return x
}

// sim runs a core against simulated peers in virtual time.
type sim struct {
	t      require.TestingT
	draw   func(lo, hi int, label string) int
	core   *Core
	cfg    Config
	now    time.Duration
	seq    int
	queue  schedule
	peers  map[PeerID]*simPeer
	size   func(height int32) int
	blocks int32

	have     map[int32]bool
	checking map[int32]bool
	received int

	// buffered holds the blocks between Check and Released.
	buffered map[int32]bool

	steps, verifyEvery int

	// replace, if there is one, is called when the core drops a peer.
	replace func(*simPeer)
}

func (s *sim) after(d time.Duration, event func() []Event) {
	s.seq++
	heap.Push(&s.queue, scheduled{s.now + d, s.seq, event})
}

func (s *sim) step(event Event) {
	epoch := time.Unix(0, 0)
	if a, ok := event.(Arrived); ok {
		p := s.peers[a.Peer]
		if p.waiting {
			p.unread = append(p.unread, event)
			return
		}
		p.waiting = true
		s.received++
	}
	for _, effect := range s.core.Step(epoch.Add(s.now), event) {
		s.apply(effect)
	}
	s.steps++
	if s.steps%s.verifyEvery == 0 {
		require.NoError(s.t, s.core.Verify(), "after %#v at %v", event,
			s.now)
	}
}

// answered lets a peer send what it has kept back.
func (s *sim) answered(id PeerID) {
	p := s.peers[id]
	require.True(s.t, p.waiting, "answered twice")
	p.waiting = false
	unread := p.unread
	p.unread = nil
	if len(unread) > 0 {
		s.after(0, func() []Event {
			if p.gone {
				return nil
			}
			return unread
		})
	}
}

func (s *sim) apply(effect Effect) {
	switch e := effect.(type) {
	case Drop:
		s.answered(e.Peer)

	case Request:
		s.serve(s.peers[e.Peer], e.Heights)

	case Check:
		require.False(s.t, s.have[e.Height], "checked twice")
		require.False(s.t, s.checking[e.Height], "checked at once")
		s.checking[e.Height] = true
		s.buffered[e.Height] = true
		s.answered(e.Peer)
		ok := s.peers[e.Peer].behavior != corrupt
		delay := time.Duration(s.draw(0, 50, "check"))
		s.after(delay*time.Millisecond, func() []Event {
			delete(s.checking, e.Height)
			s.have[e.Height] = ok
			if !ok {
				delete(s.buffered, e.Height)
			}
			if ok {
				s.after(delay*time.Millisecond, func() []Event {
					delete(s.buffered, e.Height)
					return []Event{Released{s.size(e.Height)}}
				})
			}
			if ok {
				return []Event{Checked{e.Height, Valid}}
			}
			return []Event{Checked{e.Height, Altered}}
		})

	case Disconnect:
		s.peers[e.Peer].gone = true
		if s.replace != nil {
			s.replace(s.peers[e.Peer])
			break
		}
		require.NotEqual(s.t, honest, s.peers[e.Peer].behavior,
			"honest peer dropped: %s", e.Reason)

	case Fail:
		s.t.Errorf("height %d condemned", e.Height)
		s.t.FailNow()
	}
}

// serve schedules the answers of a peer.
func (s *sim) serve(p *simPeer, heights []int32) {
	require.False(s.t, p.gone, "request to a lost peer")
	for _, height := range heights {
		if p.behavior == short {
			require.LessOrEqual(s.t, height, (s.blocks-1)/3)
		}
		require.False(s.t, s.have[height], "requested a known block")
		require.False(s.t, s.checking[height], "requested a new block")
		if p.behavior == silent {
			continue
		}

		p.free = max(p.free, s.now+p.latency) + p.perBlock
		s.after(p.free-s.now, func() []Event {
			if p.gone {
				return nil
			}
			p.served++
			switch {
			case p.behavior == pruned && height%7 == 3:
				return []Event{NotFound{p.id, height}}

			case p.behavior == leaving && p.served > 20:
				p.gone = true
				return []Event{PeerDown{p.id}}
			}

			return []Event{Arrived{p.id, height, s.size(height)}}
		})
	}
}

// run downloads the chain and returns how long that took.
func (s *sim) run(limit time.Duration) time.Duration {
	s.after(0, func() []Event { return []Event{Extended{s.blocks - 1}} })
	var tick func() []Event
	tick = func() []Event {
		s.after(250*time.Millisecond, tick)
		return []Event{Tick{}}
	}
	s.after(0, tick)

	for !s.core.Done() || len(s.have) == 0 {
		next := heap.Pop(&s.queue).(scheduled)
		s.now = next.at
		require.Less(s.t, s.now, limit, "download is stuck with %d of "+
			"%d blocks", s.core.NumHave(), s.blocks)
		for _, event := range next.event() {
			s.step(event)
		}

		// The bound on memory holds whatever the sizes are.
		sum := 0
		for height := range s.buffered {
			sum += s.size(height)
		}
		require.Equal(s.t, sum, s.core.Buffered())
		if sum > s.core.arrivedBound() {
			require.Len(s.t, s.buffered, 1)
		}
	}

	return s.now
}

func newSim(t require.TestingT, cfg Config, blocks int32,
	size func(int32) int,
	draw func(int, int, string) int) *sim {

	return &sim{
		t: t, draw: draw, core: New(cfg, 0), cfg: cfg, size: size,
		blocks: blocks, peers: make(map[PeerID]*simPeer),
		have: make(map[int32]bool), checking: make(map[int32]bool),
		buffered:    make(map[int32]bool),
		verifyEvery: 1,
	}
}

func (s *sim) addPeer(at time.Duration, p *simPeer) {
	p.id = PeerID(len(s.peers) + 1)
	s.peers[p.id] = p
	s.after(at, func() []Event {
		best := s.blocks - 1
		if p.behavior == short {
			best /= 3
		}
		return []Event{PeerUp{p.id, best}}
	})
}

// TestDownloadCompletes checks that one honest peer is enough to finish, no
// matter what the others do, and that the state stays consistent throughout.
func TestDownloadCompletes(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		draw := func(lo, hi int, label string) int {
			return rapid.IntRange(lo, hi).Draw(t, label)
		}
		cfg := DefaultConfig()
		cfg.MaxWindow = draw(4, 64, "maxWindow")
		blocks := int32(draw(1, 300, "blocks"))

		// The blocks get larger at one height, in some chains by far.
		small := draw(100, 1<<18, "small")
		large := draw(small, 4<<20, "large")
		growth := int32(draw(0, 300, "growth"))
		cfg.MaxBytes = max(small*draw(1, 100, "buffer"), 1<<18)
		cfg.MaxArrived = cfg.MaxBytes / 4 * draw(0, 4, "arrived")
		numPeers := draw(1, 8, "peers")
		if draw(0, 1, "replace") == 1 {
			cfg.Crowd = draw(1, numPeers, "crowd")
			cfg.ReviewEvery = time.Second
			cfg.MaxCrowd = draw(0, 2*numPeers, "maxCrowd")
			cfg.WidenAt = draw(0, 1<<20, "widenAt")
		}
		s := newSim(t, cfg, blocks, func(height int32) int {
			if height < growth {
				return small
			}
			return large - int(height%3)
		}, draw)

		// Another honest node takes the place of one that was slow.
		if cfg.Crowd > 0 {
			s.replace = func(p *simPeer) {
				if p.behavior == honest {
					s.addPeer(time.Second, &simPeer{
						latency:  p.latency,
						perBlock: p.perBlock,
					})
				}
			}
		}
		reliable := draw(0, numPeers-1, "reliable")
		for i := range numPeers {
			b := honest
			if i != reliable {
				b = behavior(draw(0, int(numBehaviors)-1,
					"behavior"))
			}

			// Some peers take long enough to count as stalled, but
			// do answer in the end.
			latency := draw(1, 500, "latency")
			if draw(0, 3, "slow") == 0 {
				latency = 7000
			}
			s.addPeer(time.Duration(draw(0, 3000, "join"))*
				time.Millisecond, &simPeer{
				behavior: b,
				latency:  time.Duration(latency) * time.Millisecond,
				perBlock: time.Duration(draw(0, 100, "speed")) *
					time.Millisecond,
			})
		}
		s.run(time.Hour)
	})
}

// TestInvalid checks that altered copies of a block never end the download, no
// matter how many there are, and that an invalid block does at once.
func TestInvalid(t *testing.T) {
	c := New(DefaultConfig(), 0)
	now := time.Unix(0, 0)
	c.Step(now, Extended{0})
	const numPeers = 20
	for i := range PeerID(numPeers) {
		require.Equal(t, []Effect{Request{i, []int32{0}}},
			c.Step(now, PeerUp{i, 0}))
		require.Equal(t, []Effect{Check{i, 0}},
			c.Step(now, Arrived{i, 0, 10}))
		require.Equal(t, []Effect{Disconnect{i, "invalid block"}},
			c.Step(now, Checked{0, Altered}))

		// A lost peer doesn't matter any more.
		require.Equal(t, []Effect{Check{i, 0}},
			c.Step(now, Arrived{i, 0, 10}))
		require.Empty(t, c.Step(now, Checked{0, Altered}))
		require.NoError(t, c.Verify())
	}
	c.Step(now, PeerUp{numPeers, 0})
	c.Step(now, Arrived{numPeers, 0, 10})
	require.Equal(t, []Effect{
		Disconnect{numPeers, "invalid block"}, Fail{0},
	}, c.Step(now, Checked{0, Invalid}))
	require.Empty(t, c.Step(now, PeerUp{numPeers + 1, 0}))
}

// TestUnsolicited checks that a peer can't fill the memory with blocks that it
// was not asked for.
func TestUnsolicited(t *testing.T) {
	const size = 1 << 18
	cfg := DefaultConfig()
	cfg.MaxBytes = 10 * size
	c := New(cfg, 0)
	now := time.Unix(0, 0)
	c.Step(now, Extended{1000})
	c.Step(now, PeerUp{1, 1000})
	for h := int32(1000); h > 500; h-- {
		c.Step(now, Arrived{1, h, size})
		require.LessOrEqual(t, c.Buffered(), cfg.MaxBytes)
		require.NoError(t, c.Verify())
	}
}

// TestThroughput checks that the download uses most of the bandwidth that the
// peers have together, although one of them never answers and one is slow.
func TestThroughput(t *testing.T) {
	const blocks = 20000
	draw := func(lo, hi int, label string) int { return lo }
	s := newSim(t, DefaultConfig(), blocks, func(int32) int {
		return 1 << 18
	}, draw)

	s.verifyEvery = 1000

	// Four fast peers deliver 100 blocks per second each. The distance to
	// them requires a window of more than 50 blocks.
	for i := range 4 {
		s.addPeer(0, &simPeer{
			latency:  time.Duration(500+20*i) * time.Millisecond,
			perBlock: 10 * time.Millisecond,
		})
	}
	s.addPeer(0, &simPeer{latency: time.Second, perBlock: time.Second})
	s.addPeer(0, &simPeer{behavior: silent})

	took := s.run(time.Hour)
	ideal := blocks * 10 * time.Millisecond / 4
	t.Logf("took %v, ideal %v, %d duplicates", took, ideal,
		s.received-blocks)
	require.Less(t, took, ideal*12/10)

	// Only blocks at the very end are requested twice.
	require.Less(t, s.received-blocks, blocks/40)
}

// mixedPeers downloads large blocks from peers whose speeds are between 1.5 and 60
// MB/s and evenly spread on a logarithmic scale. A peer that is dropped is replaced
// by a random one after a while. It returns the speed of the download in MB/s, the
// sum of the first peers' speeds, and how many were dropped.
func mixedPeers(t *testing.T, cfg Config, seed uint64, numPeers int,
	blocks int32) (float64, float64, int) {

	// A block takes up about 3.3 times its size.
	const raw = 1_600_000
	draw := func(lo, hi int, label string) int { return lo }
	s := newSim(t, cfg, blocks, func(int32) int { return raw * 33 / 10 }, draw)
	s.verifyEvery = 10_000

	rng := rand.New(rand.NewPCG(seed, 0))
	add := func(at time.Duration) float64 {
		speed := 1.5 * math.Pow(40, rng.Float64())
		s.addPeer(at, &simPeer{
			latency: time.Duration(30+rng.IntN(200)) *
				time.Millisecond,
			perBlock: time.Duration(raw / speed * 1e3),
		})

		return speed
	}
	dropped := 0
	s.replace = func(*simPeer) {
		dropped++
		add(time.Duration(1+rng.IntN(30)) * time.Second)
	}
	sum := 0.0
	for range numPeers {
		sum += add(0)
	}
	took := s.run(10 * time.Hour)

	return float64(blocks) * raw / 1e6 / took.Seconds(), sum, dropped
}

// TestSlowPeersLeaveMemory checks that slow peers don't take the memory that the
// blocks of fast ones need.
func TestSlowPeersLeaveMemory(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBytes = 768 << 20
	speed, sum, dropped := mixedPeers(t, cfg, 1, 16, 20_000)
	t.Logf("%.0f MB/s, the peers have %.0f", speed, sum)
	require.Greater(t, speed, 0.85*sum)
	require.Zero(t, dropped)
}

// TestSlowPeersAreReplaced checks that a long download gets faster than its first
// peers.
func TestSlowPeersAreReplaced(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBytes = 2 << 30
	cfg.Crowd = 16
	speeds, sums := 0.0, 0.0
	for seed := range uint64(4) {
		speed, sum, dropped := mixedPeers(t, cfg, seed, 16, 100_000)
		t.Logf("%.0f MB/s, the first peers have %.0f, %d dropped", speed,
			sum, dropped)
		require.Positive(t, dropped)
		speeds, sums = speeds+speed, sums+sum
	}
	require.Greater(t, speeds, 1.2*sums)
}

// TestReview checks when the slowest peers are dropped.
func TestReview(t *testing.T) {
	// Each peer delivers the given number of blocks per second for some
	// periods. The result says who was dropped.
	review := func(crowd int, best int32, stuck bool, rates ...int) []PeerID {
		cfg := DefaultConfig()
		cfg.Crowd, cfg.MaxBytes = crowd, 64<<20
		cfg.HedgeAfter = time.Hour
		c := New(cfg, 0)
		now := time.Unix(0, 0)
		asked := make(map[PeerID][]int32)
		var dropped []PeerID
		step := func(event Event) {
			for _, effect := range c.Step(now, event) {
				switch e := effect.(type) {
				case Request:
					asked[e.Peer] = append(asked[e.Peer],
						e.Heights...)
				case Disconnect:
					dropped = append(dropped, e.Peer)
					delete(asked, e.Peer)
				}
			}
		}
		step(Extended{best})
		for i := range rates {
			step(PeerUp{PeerID(i), best})
		}
		if stuck {
			c.buffered = cfg.MaxBytes * 3 / 4
		}
		for range 61 {
			now = now.Add(time.Second)
			for i, rate := range rates {
				id := PeerID(i)
				for range min(rate, len(asked[id])) {
					h := asked[id][0]
					asked[id] = asked[id][1:]
					step(Arrived{id, h, 100})
					step(Checked{h, Valid})
					step(Released{100})
				}
			}
			step(Tick{})
			require.NoError(t, c.Verify())
		}

		return dropped
	}
	const long = 5_000
	require.Equal(t, []PeerID{1}, review(3, long, false, 10, 1, 10))

	// The others are about as fast.
	require.Empty(t, review(3, long, false, 5, 4, 5))

	// A quarter of the connections may change at once, the slowest first. Then
	// there must be others to take their places.
	require.Equal(t, []PeerID{6, 1},
		review(8, long, false, 10, 3, 10, 10, 4, 10, 1, 10))

	// There is still a free connection, or no other node.
	require.Empty(t, review(4, long, false, 10, 1, 10))
	require.Empty(t, review(0, long, false, 10, 1, 10))

	// This node is slow, or the end is near.
	require.Empty(t, review(3, long, true, 10, 1, 10))
	require.Empty(t, review(3, 200, false, 10, 1, 10))
}

// TestStalledPeersHoldNoMemory checks that a block can be requested again when
// silent peers account for the whole memory budget. The model in
// formal/tla/blockfetch found that it could not.
func TestStalledPeersHoldNoMemory(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBytes = 1 << 18
	cfg.HedgeAfter = time.Hour
	c := New(cfg, 0)

	now := time.Unix(0, 0)
	c.Step(now, Extended{0})
	require.Equal(t, []Effect{Request{1, []int32{0}}},
		c.Step(now, PeerUp{1, 0}))
	require.Empty(t, c.Step(now, PeerUp{2, 0}))
	require.Equal(t, []Effect{Request{2, []int32{0}}},
		c.Step(now.Add(cfg.StallAfter), Tick{}))
}

// TestWindowFollowsBandwidth checks that a peer has no more blocks in flight
// than it delivers in a few seconds.
func TestWindowFollowsBandwidth(t *testing.T) {
	cfg := DefaultConfig()
	c := New(cfg, 0)
	now := time.Unix(0, 0)
	inFlight := make(map[int32]bool)
	step := func(event Event) {
		for _, effect := range c.Step(now, event) {
			if r, ok := effect.(Request); ok {
				for _, height := range r.Heights {
					inFlight[height] = true
				}
			}
		}
	}
	step(Extended{100_000})
	step(PeerUp{1, 100_000})

	// Deliver the lowest blocks at the given rate, which is per second.
	next := int32(0)
	deliver := func(seconds, rate int) {
		for range seconds * rate {
			now = now.Add(time.Second / time.Duration(rate))
			require.True(t, inFlight[next])
			delete(inFlight, next)
			step(Arrived{1, next, 1000})
			step(Checked{next, Valid})
			step(Released{1000})
			step(Tick{})
			next++
		}
	}
	deliver(10, 200)
	require.Greater(t, len(inFlight), 100)
	deliver(120, 5)
	require.LessOrEqual(t, len(inFlight), 25)
}

// TestHedge checks that an idle peer takes over from one that is merely slow,
// but only after a while, and from a single one.
func TestHedge(t *testing.T) {
	cfg := DefaultConfig()
	c := New(cfg, 0)
	now := time.Unix(0, 0)
	c.Step(now, Extended{0})
	require.Equal(t, []Effect{Request{1, []int32{0}}},
		c.Step(now, PeerUp{1, 0}))
	require.Empty(t, c.Step(now, PeerUp{2, 0}))
	now = now.Add(cfg.HedgeAfter - 1)
	require.Empty(t, c.Step(now, Tick{}))
	now = now.Add(1)
	require.Equal(t, []Effect{Request{2, []int32{0}}}, c.Step(now, Tick{}))
	require.Empty(t, c.Step(now, PeerUp{3, 0}))
	require.Equal(t, []Effect{Check{2, 0}}, c.Step(now, Arrived{2, 0, 9}))
	require.Equal(t, []Effect{Drop{1, 0}}, c.Step(now, Arrived{1, 0, 9}))
}

// TestEvictedPeerRecovers checks that a peer whose only request has been given up
// can be asked again after it has answered.
func TestEvictedPeerRecovers(t *testing.T) {
	cfg := DefaultConfig()
	c := New(cfg, 0)
	now := time.Unix(0, 0)
	c.Step(now, Extended{0})
	for i := range PeerID(3) {
		require.Equal(t, []Effect{Request{i, []int32{0}}},
			c.Step(now, PeerUp{i, 0}))
		now = now.Add(cfg.StallAfter)
		require.Empty(t, c.Step(now, Tick{}))
		require.NoError(t, c.Verify())
	}
	require.Equal(t, []PeerID{1, 2}, c.requests[0].owners)
	require.Equal(t, []Effect{Check{0, 0}}, c.Step(now, Arrived{0, 0, 9}))
	require.False(t, c.peers[0].stalled)
	c.Step(now, Checked{0, Valid})
	c.Step(now, PeerUp{0, 1})
	require.Equal(t, []Effect{Request{0, []int32{1}}},
		c.Step(now, Extended{1}))
}

// TestShortPeer checks that a peer is dropped once it has nothing to offer, and
// not before.
func TestShortPeer(t *testing.T) {
	c := New(DefaultConfig(), 0)
	now := time.Unix(0, 0)
	c.Step(now, PeerUp{1, 1})

	// Without headers, nothing is known to be missing.
	require.Empty(t, c.Step(now, Tick{}))
	require.Equal(t, []Effect{Request{1, []int32{0, 1}}},
		c.Step(now, Extended{9}))
	for h := range int32(2) {
		require.Empty(t, c.Step(now, Tick{}))
		c.Step(now, Arrived{1, h, 9})
		c.Step(now, Checked{h, Valid})
	}
	require.Equal(t, []Effect{Disconnect{1, "chain too short"}},
		c.Step(now, Tick{}))
	require.NoError(t, c.Verify())
}

// TestGrowth checks what happens when blocks turn out to be larger than those
// before them, after many of them have been requested.
func TestGrowth(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBytes = 1000
	cfg.MinWindow, cfg.MaxWindow = 4, 4
	c := New(cfg, 0)
	c.estimate = 100
	now := time.Unix(0, 0)
	step := func(event Event, want ...Effect) {
		t.Helper()
		got := c.Step(now, event)
		require.Equal(t, append([]Effect{}, want...),
			append([]Effect{}, got...))
		require.NoError(t, c.Verify())
	}
	step(Extended{99})
	step(PeerUp{1, 99}, Request{1, []int32{0, 1, 2, 3}})
	step(PeerUp{2, 99}, Request{2, []int32{4, 5, 6, 7}})

	step(Arrived{1, 0, 600}, Check{1, 0})
	step(Checked{0, Valid})
	step(Arrived{1, 1, 700})

	// A smaller block that would fit waits too, or the large one might wait
	// forever.
	step(Arrived{2, 4, 100})

	// The peers can't send, so they are not to blame. Nobody else is asked
	// for the rest of their blocks either.
	now = now.Add(time.Hour)
	step(Tick{})
	step(Released{600}, Check{1, 1}, Check{2, 4})

	// The clock starts again from there.
	now = now.Add(cfg.StallAfter - 1)
	step(Tick{})

	// A block that waits goes with its peer, and is requested again.
	step(Arrived{2, 5, 300})
	step(PeerDown{2}, Drop{2, 5})
	step(Released{700})
	step(PeerUp{3, 7})
	step(Arrived{1, 2, 100}, Check{1, 2})
	step(Arrived{1, 3, 100}, Check{1, 3}, Request{1, []int32{5}})
}

// TestWaitingBlock checks what else may come while a block waits for memory.
func TestWaitingBlock(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBytes = 1000
	cfg.MinWindow, cfg.MaxWindow = 2, 2
	c := New(cfg, 0)
	c.estimate = 1
	now := time.Unix(0, 0)
	step := func(event Event, want ...Effect) {
		t.Helper()
		got := c.Step(now, event)
		require.Equal(t, append([]Effect{}, want...),
			append([]Effect{}, got...))
		require.NoError(t, c.Verify())
	}
	step(Extended{1})
	step(PeerUp{1, 9}, Request{1, []int32{0, 1}})
	now = now.Add(cfg.HedgeAfter)
	step(PeerUp{4, 9}, Request{4, []int32{0, 1}})
	step(Extended{5})
	step(PeerUp{2, 9}, Request{2, []int32{2, 3}})
	step(PeerUp{3, 9}, Request{3, []int32{4, 5}})
	step(Arrived{1, 0, 600}, Check{1, 0})
	step(Checked{0, Valid})
	step(Arrived{1, 1, 700})

	// Another copy of the block that waits is not needed, and one of a block
	// that is there already isn't either.
	step(Arrived{4, 0, 600}, Drop{4, 0})
	step(Arrived{4, 1, 700}, Drop{4, 1})

	// Peer 4 has nothing to do, but the others aren't late.
	now = now.Add(cfg.HedgeAfter)
	step(Tick{})

	// A block from a peer that has left can't wait, even if it is small and
	// somebody else was asked for it.
	step(Arrived{9, 4, 100}, Drop{9, 4})

	// What waits needs memory too, whatever is expected of new blocks.
	c.estimate = 1
	step(Extended{6})

	// A caller that reads too much loses that block, but not for good.
	step(Arrived{1, 6, 100}, Drop{1, 6})
	require.Contains(t, c.Step(now, Released{600}), Check{1, 1})
	require.NoError(t, c.Verify())
}

// TestReconnect checks that peers can't fill the memory by sending a block,
// leaving and coming back.
func TestReconnect(t *testing.T) {
	const numPeers = 100
	cfg := DefaultConfig()
	cfg.MaxBytes = 1000
	cfg.MinWindow, cfg.MaxWindow = 1, 1
	c := New(cfg, 0)
	c.estimate = 1
	now := time.Unix(0, 0)
	c.Step(now, Extended{1000})
	for i := range int32(numPeers) {
		require.Equal(t, []Effect{Request{PeerID(i), []int32{i}}},
			c.Step(now, PeerUp{PeerID(i), 1000}))
	}
	require.Equal(t, []Effect{Check{0, 0}},
		c.Step(now, Arrived{0, 0, 1000}))
	for i := int32(1); i < numPeers; i++ {
		id := PeerID(i)
		require.Empty(t, c.Step(now, Arrived{id, i, 1000}))
		require.Equal(t, 1000, c.heldBytes)
		require.Equal(t, []Effect{Drop{id, i}},
			c.Step(now, PeerDown{id}))

		// Another block may have been on its way.
		require.Equal(t, []Effect{Drop{id, i}},
			c.Step(now, Arrived{id, i, 1000}))
		require.Zero(t, c.heldBytes)
		require.NoError(t, c.Verify())
	}
}

// TestWiden checks when the crowd grows.
func TestWiden(t *testing.T) {
	// Four peers each deliver one block of 100 bytes per second for half a
	// minute. The result has the crowds that were asked for.
	widen := func(maxCrowd, widenAt int, stuck bool) []int {
		cfg := DefaultConfig()
		cfg.Crowd, cfg.MaxCrowd, cfg.WidenAt = 4, maxCrowd, widenAt
		cfg.MaxBytes, cfg.HedgeAfter = 64<<20, time.Hour
		c := New(cfg, 0)
		now := time.Unix(0, 0)
		asked := make(map[PeerID][]int32)
		var crowds []int
		step := func(event Event) {
			for _, effect := range c.Step(now, event) {
				switch e := effect.(type) {
				case Request:
					asked[e.Peer] = append(asked[e.Peer],
						e.Heights...)
				case Widen:
					crowds = append(crowds, e.Peers)
				}
			}
		}
		step(Extended{10_000})
		for i := range PeerID(4) {
			step(PeerUp{i, 10_000})
		}
		if stuck {
			c.buffered = cfg.MaxBytes * 3 / 4
		}
		for range 31 {
			now = now.Add(time.Second)
			for id := range PeerID(4) {
				h := asked[id][0]
				asked[id] = asked[id][1:]
				step(Arrived{id, h, 100})
				step(Checked{h, Valid})
				step(Released{100})
			}
			step(Tick{})
			require.NoError(t, c.Verify())
		}

		return crowds
	}

	// The fifth peer never comes, so no more are asked for.
	require.Equal(t, []int{5}, widen(8, 50, false))

	// The peers are too slow, or this node is, or no more are allowed.
	require.Empty(t, widen(8, 200, false))
	require.Empty(t, widen(8, 50, true))
	require.Empty(t, widen(4, 50, false))
	require.Empty(t, widen(0, 50, false))
}

// TestArrivedBound checks that a block waits once the blocks that wait for
// their checks take up MaxArrived, while there is still room to ask for more.
func TestArrivedBound(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBytes, cfg.MaxArrived = 2000, 500
	cfg.MinWindow, cfg.MaxWindow = 2, 2
	c := New(cfg, 0)
	c.estimate = 300
	now := time.Unix(0, 0)
	step := func(event Event) []Effect {
		t.Helper()
		effects := c.Step(now, event)
		require.NoError(t, c.Verify())

		return effects
	}
	step(Extended{9})
	step(PeerUp{1, 9})
	require.Contains(t, step(Arrived{1, 0, 300}), Check{1, 0})
	require.NotContains(t, step(Arrived{1, 1, 300}), Check{1, 1})
	require.Equal(t, 300, c.Buffered())

	// MaxBytes has room for the blocks of another peer.
	effects := step(PeerUp{2, 9})
	require.Len(t, effects, 1)
	require.IsType(t, Request{}, effects[0])

	// The block that waited is passed on once there is room for it.
	require.Contains(t, step(Released{300}), Check{1, 1})
	require.Equal(t, 300, c.Buffered())
}
