// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// plainContext hides the type of the chain, so that no search is remembered.
type plainContext struct{ ChainCtx }

// TestPrevTestNetDifficulty compares searches that go on from the last one with
// searches of their own, on branches with long runs of minimum difficulty.
func TestPrevTestNetDifficulty(t *testing.T) {
	params := chaincfg.TestNet3Params
	b := newFakeChain(&params)
	rng := rand.New(rand.NewPCG(1, 2))
	nodes := []*blockNode{b.bestChain.Genesis()}
	parent := nodes[0]
	for i := range 20_000 {
		// Real blocks get rarer, and sometimes another branch grows.
		bits := params.PowLimitBits
		if rng.IntN(1+i/10) == 0 {
			bits = 0x1c000000 + uint32(i) + 1
		}
		if rng.IntN(100) == 0 {
			parent = nodes[len(nodes)-1-rng.IntN(min(len(nodes), 3000))]
		}
		node := newBlockNode(&wire.BlockHeader{
			PrevBlock: parent.hash, Bits: bits, Nonce: uint32(i),
		}, parent)
		nodes = append(nodes, node)
		parent = node

		// Not every header needs a search.
		if rng.IntN(3) == 0 {
			continue
		}
		require.Equal(t, findPrevTestNetDifficulty(node, plainContext{b}),
			findPrevTestNetDifficulty(node, b), "node %d", i)
	}
}
