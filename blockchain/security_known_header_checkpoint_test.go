// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestKnownSideHeaderAfterCheckpoint keeps an already validated side header
// usable after the best chain reaches a later checkpoint.
func TestKnownSideHeaderAfterCheckpoint(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)

	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	first, _, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)
	_, _, err = chain.ProcessBlock(first, BFNone)
	require.NoError(t, err)

	mainSecond, _, err := newBlock(chain, first, nil)
	require.NoError(t, err)
	mainThird, _, err := newBlock(chain, mainSecond, nil)
	require.NoError(t, err)
	checkpoints := []chaincfg.Checkpoint{{Height: 3, Hash: mainThird.Hash()}}
	chain.checkpoints = checkpoints
	chain.checkpointsByHeight = map[int32]*chaincfg.Checkpoint{
		3: &checkpoints[0],
	}

	sideSecond, _, err := newBlock(chain, first, nil)
	require.NoError(t, err)
	sideSecond.MsgBlock().Header.Timestamp =
		sideSecond.MsgBlock().Header.Timestamp.Add(time.Second)
	require.True(t, testhelper.SolveBlock(&sideSecond.MsgBlock().Header))
	_, err = chain.ProcessBlockHeader(&sideSecond.MsgBlock().Header,
		BFNone, false)
	require.NoError(t, err)
	_, err = chain.ProcessBlockHeader(&mainSecond.MsgBlock().Header,
		BFNone, false)
	require.NoError(t, err)
	_, err = chain.ProcessBlockHeader(&mainThird.MsgBlock().Header,
		BFNone, false)
	require.NoError(t, err)

	_, _, err = chain.ProcessBlock(mainSecond, BFNone)
	require.NoError(t, err)
	_, _, err = chain.ProcessBlock(mainThird, BFNone)
	require.NoError(t, err)
	require.Equal(t, *mainThird.Hash(), chain.BestSnapshot().Hash)

	isMain, err := chain.ProcessBlockHeader(&sideSecond.MsgBlock().Header,
		BFNone, false)
	require.NoError(t, err)
	require.False(t, isMain)
}
