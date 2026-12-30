// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package dialer

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// TestLimits runs random events and checks the limits after each of them.
func TestLimits(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		draw := func(lo, hi int, label string) int {
			return rapid.IntRange(lo, hi).Draw(t, label)
		}
		cfg := DefaultConfig(draw(1, 8, "slots"))
		cfg.PerGroup = draw(1, 3, "perGroup")
		cfg.PerSource = draw(1, 20, "perSource")
		cfg.MaxNodes = draw(1, 50, "maxNodes")
		c := New(cfg, rand.New(rand.NewPCG(uint64(draw(0, 1<<30,
			"seed")), 0)))

		now := time.Unix(0, 0)
		var open []string
		closedAt := make(map[string]time.Time)
		for range draw(1, 60, "steps") {
			now = now.Add(time.Duration(draw(0, 3000, "pause")) *
				time.Millisecond)
			var event Event = Tick{}
			switch kind := draw(0, 3, "kind"); {
			case kind == 0:
				e := Learned{Source: fmt.Sprint(draw(0, 4,
					"source"))}
				for range draw(0, 10, "nodes") {
					i := draw(0, 99, "node")
					n := Node{Addr: fmt.Sprint(i)}
					if i%10 > 0 {
						n.Group = fmt.Sprint(i % 10)
					}
					e.Nodes = append(e.Nodes, n)
				}
				event = e

			case kind == 1 && len(open) > 0:
				i := draw(0, len(open)-1, "close")
				event = Closed{open[i], draw(0, 1, "useful") == 1}
				closedAt[open[i]] = now
				open = append(open[:i:i], open[i+1:]...)

			case kind == 3:
				event = Widen{draw(1, 12, "widen")}
			}
			for _, dial := range c.Step(now, event) {
				require.NotContains(t, open, dial.Addr)
				if at, ok := closedAt[dial.Addr]; ok {
					require.GreaterOrEqual(t, now.Sub(at),
						cfg.MinWait)
				}
				open = append(open, dial.Addr)
			}
			require.Equal(t, len(open), c.open)
			require.NoError(t, c.Verify())
		}
	})
}

// group returns the nodes of a group.
func group(name string, num int) []Node {
	nodes := make([]Node, num)
	for i := range nodes {
		nodes[i] = Node{fmt.Sprintf("%s.%d", name, i), name}
	}

	return nodes
}

// TestOneNetwork checks that a network with nearly all addresses gets one
// connection, and doesn't keep others from getting theirs.
func TestOneNetwork(t *testing.T) {
	c := New(DefaultConfig(5), rand.New(rand.NewPCG(1, 2)))
	nodes := append(group("evil", 900), group("a", 2)...)
	nodes = append(nodes, group("b", 1)...)
	groups := make(map[string]int)
	now := time.Unix(0, 0)
	for _, dial := range c.Step(now, Learned{"seed", nodes}) {
		groups[c.nodes[dial.Addr].Group]++
	}
	require.Equal(t, map[string]int{"evil": 1, "a": 1, "b": 1}, groups)
	require.Empty(t, c.Step(now, Tick{}))

	// Those that the user has chosen are not limited.
	require.ElementsMatch(t, []Dial{{"mine"}, {"too"}},
		c.Step(now, Learned{"", []Node{{Addr: "mine"}, {Addr: "too"}}}))
}

// TestManySources checks that a source that names many nodes, all of them in
// groups of their own, doesn't delay the only good one for long, even if it has
// named that one first.
func TestManySources(t *testing.T) {
	const rounds = 200
	total := 0
	for seed := range uint64(rounds) {
		c := New(DefaultConfig(1), rand.New(rand.NewPCG(seed, 0)))
		now := time.Unix(0, 0)
		good := Node{"good", "good"}
		nodes := []Node{good}
		for i := range 5000 {
			nodes = append(nodes, group(fmt.Sprint(i), 1)...)
		}
		dials := c.Step(now, Learned{"evil", nodes})
		c.Step(now, Learned{"seed", append(group("other", 1), good)})
		require.Len(t, c.nodes, c.cfg.PerSource+1)

		for dials[0].Addr != good.Addr {
			c.Step(now, Closed{dials[0].Addr, false})
			dials = c.Step(now, Tick{})
			require.Len(t, dials, 1)
			total++
		}
	}

	// Without the choice of a source it would be 500 on average.
	require.Less(t, total/rounds, 10)
}

// TestWait checks how long a node is left alone.
func TestWait(t *testing.T) {
	cfg := DefaultConfig(1)
	c := New(cfg, rand.New(rand.NewPCG(1, 2)))
	now := time.Unix(0, 0)
	dial := []Dial{{"x"}}
	require.Equal(t, dial, c.Step(now, Learned{"", []Node{{Addr: "x"}}}))
	want := cfg.MinWait
	for i := range 20 {
		useful := i == 15
		if useful {
			want = cfg.MinWait
		}
		require.Empty(t, c.Step(now, Closed{"x", useful}))
		require.Empty(t, c.Step(now.Add(want-1), Tick{}))
		now = now.Add(want)
		require.Equal(t, dial, c.Step(now, Tick{}))
		want = min(2*want, cfg.MaxWait)
	}
}

// TestWiden checks that more slots are filled at once, and never taken away.
func TestWiden(t *testing.T) {
	c := New(DefaultConfig(2), rand.New(rand.NewPCG(1, 2)))
	now := time.Unix(0, 0)
	var nodes []Node
	for i := range 10 {
		nodes = append(nodes, Node{Addr: fmt.Sprint(i)})
	}
	require.Len(t, c.Step(now, Learned{Source: "a", Nodes: nodes}), 2)
	require.Len(t, c.Step(now, Widen{5}), 3)
	require.Empty(t, c.Step(now, Widen{1}))
	require.NoError(t, c.Verify())
}
