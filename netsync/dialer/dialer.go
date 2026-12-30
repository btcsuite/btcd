// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package dialer decides which nodes to connect to.
//
// Addresses come from others, who may want all connections to lead to them. So
// the package limits what a network of addresses and a source of addresses can
// get:
//
//   - Only a few connections go to the same network group, because addresses
//     that are close to each other are cheap to get together.
//   - The next address comes from a random source, then from a random group of
//     that source. Many addresses don't make a source or a group more likely.
//
// The package is a pure core like blockfetch. Core.Step takes an event and the
// time, and returns the connections to open. The only randomness is that of the
// generator given to New.
package dialer

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"time"
)

// Node is a node that one can connect to.
type Node struct {
	// Addr is the address to dial, which identifies the node.
	Addr string

	// Group is the network that the node belongs to. Nodes without one were
	// chosen by the user, and the limit for groups doesn't apply to them.
	Group string
}

// Event is something that the core has to know.
type Event interface{ dialEvent() }

// Learned adds nodes. Source says who named them. Peers of the same group are one
// source.
type Learned struct {
	Source string
	Nodes  []Node
}

// Closed says that a connection has ended, or that the attempt has failed. A node
// is Useful if it could be reached and did nothing wrong.
type Closed struct {
	Addr   string
	Useful bool
}

// Widen raises the number of slots. It never lowers it.
type Widen struct{ Slots int }

// Tick only lets time pass. It is expected a few times per second.
type Tick struct{}

func (Learned) dialEvent() {}
func (Closed) dialEvent()  {}
func (Widen) dialEvent()   {}
func (Tick) dialEvent()    {}

// Dial asks for a connection to a node. It must be followed by one Closed.
type Dial struct{ Addr string }

// Config holds the limits.
type Config struct {
	// Slots is the number of connections, including attempts.
	Slots int

	// PerGroup is the number of these that may go to the same group.
	PerGroup int

	// MinWait is how long to leave a node alone after its connection has
	// ended. This doubles each time that the node was of no use, up to
	// MaxWait.
	MinWait, MaxWait time.Duration

	// MaxNodes is the number of nodes to remember in all, and PerSource the
	// number from each source. A node counts once for each of its sources.
	MaxNodes, PerSource int
}

// DefaultConfig returns the limits for a number of connections.
func DefaultConfig(slots int) Config {
	return Config{
		Slots:    slots,
		PerGroup: 1,
		MinWait:  time.Second,
		MaxWait:  10 * time.Minute,
		MaxNodes: 20_000,

		// This is the most that fits into one message.
		PerSource: 1000,
	}
}

// node is a Node with its history.
type node struct {
	Node
	open bool

	// next is the earliest time for another attempt, and wait how long to
	// wait after the next failure.
	next time.Time
	wait time.Duration
}

// source is what one source has named, in that order.
type source struct {
	name  string
	nodes []*node
}

// Core is the state of the connections. The zero value is not usable, see New.
type Core struct {
	cfg     Config
	rand    *rand.Rand
	nodes   map[string]*node
	sources []*source
	numRefs int

	// open is the number of connections, and groups how many of them go to
	// each group.
	open   int
	groups map[string]int
}

// New returns a core without any nodes.
func New(cfg Config, rng *rand.Rand) *Core {
	return &Core{
		cfg: cfg, rand: rng, nodes: make(map[string]*node),
		groups: make(map[string]int),
	}
}

// Step applies an event and returns the connections to open.
func (c *Core) Step(now time.Time, event Event) []Dial {
	switch e := event.(type) {
	case Learned:
		c.learned(e)

	case Closed:
		// The slot is filled by the next tick, so that nodes that refuse
		// connections aren't all tried in a moment.
		c.closed(now, e)
		return nil

	case Widen:
		c.cfg.Slots = max(c.cfg.Slots, e.Slots)
	}

	var dials []Dial
	for c.open < c.cfg.Slots {
		n := c.pick(now)
		if n == nil {
			break
		}
		n.open = true
		c.open++
		if n.Group != "" {
			c.groups[n.Group]++
		}
		dials = append(dials, Dial{n.Addr})
	}

	return dials
}

func (c *Core) learned(e Learned) {
	i := slices.IndexFunc(c.sources, func(s *source) bool {
		return s.name == e.Source
	})
	if i < 0 {
		i = len(c.sources)
		c.sources = append(c.sources, &source{name: e.Source})
	}
	s := c.sources[i]
	named := make(map[string]bool, len(s.nodes))
	for _, n := range s.nodes {
		named[n.Addr] = true
	}
	for _, added := range e.Nodes {
		if named[added.Addr] {
			continue
		}
		if len(s.nodes) >= c.cfg.PerSource ||
			c.numRefs >= c.cfg.MaxNodes {

			return
		}

		// The first one to name a node must not be able to hide it among
		// others, so it belongs to every source that names it.
		n := c.nodes[added.Addr]
		if n == nil {
			n = &node{Node: added, wait: c.cfg.MinWait}
			c.nodes[added.Addr] = n
		}
		named[added.Addr] = true
		s.nodes = append(s.nodes, n)
		c.numRefs++
	}
}

func (c *Core) closed(now time.Time, e Closed) {
	n := c.nodes[e.Addr]
	if n == nil || !n.open {
		return
	}
	n.open = false
	c.open--
	if n.Group != "" {
		c.groups[n.Group]--
		if c.groups[n.Group] == 0 {
			delete(c.groups, n.Group)
		}
	}
	if e.Useful {
		n.wait = c.cfg.MinWait
	}
	n.next = now.Add(n.wait)
	n.wait = min(2*n.wait, c.cfg.MaxWait)
}

// allowed returns whether a node may be dialed now.
func (c *Core) allowed(n *node, now time.Time) bool {
	return !n.open && !n.next.After(now) &&
		(n.Group == "" || c.groups[n.Group] < c.cfg.PerGroup)
}

// pick chooses a node that may be dialed: a random source, a random group of it,
// and a random node of that. It returns nil if there is none.
func (c *Core) pick(now time.Time) *node {
	var sources []*source
	for _, s := range c.sources {
		if slices.ContainsFunc(s.nodes, func(n *node) bool {
			return c.allowed(n, now)
		}) {
			sources = append(sources, s)
		}
	}
	if len(sources) == 0 {
		return nil
	}
	s := sources[c.rand.IntN(len(sources))]

	// Each node without a group is one of its own.
	var groups [][]*node
	index := make(map[string]int)
	for _, n := range s.nodes {
		if !c.allowed(n, now) {
			continue
		}
		i, ok := index[n.Group]
		if !ok || n.Group == "" {
			i = len(groups)
			index[n.Group] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], n)
	}
	group := groups[c.rand.IntN(len(groups))]

	return group[c.rand.IntN(len(group))]
}

// Verify returns an error if the state contradicts itself or a limit is broken.
// It is meant for tests.
func (c *Core) Verify() error {
	open, groups, refs := 0, make(map[string]int), 0
	for addr, n := range c.nodes {
		if addr != n.Addr {
			return fmt.Errorf("node %s is stored as %s", n.Addr, addr)
		}
		if !n.open {
			continue
		}
		open++
		if n.Group != "" {
			groups[n.Group]++
		}
	}
	if open != c.open || open > c.cfg.Slots {
		return fmt.Errorf("%d connections, %d recorded, %d allowed",
			open, c.open, c.cfg.Slots)
	}
	if len(groups) != len(c.groups) {
		return fmt.Errorf("%d groups, %d recorded", len(groups),
			len(c.groups))
	}
	for group, num := range groups {
		if num != c.groups[group] || num > c.cfg.PerGroup {
			return fmt.Errorf("%d connections to group %s, %d "+
				"recorded, %d allowed", num, group,
				c.groups[group], c.cfg.PerGroup)
		}
	}
	for _, s := range c.sources {
		refs += len(s.nodes)
		if len(s.nodes) > c.cfg.PerSource {
			return fmt.Errorf("source %s has %d nodes", s.name,
				len(s.nodes))
		}
	}
	if refs != c.numRefs || refs > c.cfg.MaxNodes {
		return fmt.Errorf("%d nodes from all sources, %d recorded",
			refs, c.numRefs)
	}

	return nil
}
