// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestHandoffQueue checks that a block in the queue of the writer holds no more
// memory than is counted for it, which excludes its transactions.
func TestHandoffQueue(t *testing.T) {
	block := btcutil.NewBlock(chaincfg.MainNetParams.GenesisBlock)
	raw, err := block.Bytes()
	require.NoError(t, err)

	h := &Handoff{}
	h.changed = sync.NewCond(&h.mu)
	require.NoError(t, h.StoreBlock(block, false))
	require.Len(t, h.queue, 1)
	queued := h.queue[0].block
	require.Empty(t, queued.MsgBlock().Transactions)
	require.Equal(t, block.Hash(), queued.Hash())
	got, err := queued.Bytes()
	require.NoError(t, err)
	require.Equal(t, raw, got)
	require.GreaterOrEqual(t, h.queued, len(raw))
}
