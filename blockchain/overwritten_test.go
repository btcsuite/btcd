// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
)

// TestOverwrittenCoinBases checks that a coinbase only counts as overwritten
// once the chain holds the block that did it.
func TestOverwrittenCoinBases(t *testing.T) {
	nodes := chainedNodes(nil, 91890)
	nodes[91842].hash = *block91842Hash
	nodes[91880].hash = *block91880Hash
	chain := &BlockChain{bestHeader: newChainView(nodes[len(nodes)-1])}

	for _, test := range []struct {
		tip  int32
		want []int32
	}{
		{1, nil},
		{91841, nil},
		{91842, []int32{91812}},
		{91879, []int32{91812}},
		{91880, []int32{91722, 91812}},
		{91889, []int32{91722, 91812}},
	} {
		require.Equal(t, test.want, chain.OverwrittenCoinBases(test.tip),
			test.tip)
	}

	// On another chain the same heights mean nothing.
	nodes[91842].hash = chainhash.Hash{1}
	require.Equal(t, []int32{91722}, chain.OverwrittenCoinBases(91889))
	nodes[91880].hash = chainhash.Hash{2}
	require.Empty(t, chain.OverwrittenCoinBases(91889))

	// Nor do they if the headers don't reach them.
	short := &BlockChain{bestHeader: newChainView(nodes[91841])}
	require.Empty(t, short.OverwrittenCoinBases(91889))
}
