// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestCheckpointedTo checks that a checkpoint only counts once the headers get
// there, and that it tells which blocks have no scripts to run.
func TestCheckpointedTo(t *testing.T) {
	blocks, err := loadBlocks("blk_0_to_4.dat.bz2")
	require.NoError(t, err)
	params := chaincfg.MainNetParams
	checkpoints := []chaincfg.Checkpoint{
		{Height: 1, Hash: blocks[1].Hash()},
		{Height: 3, Hash: blocks[3].Hash()},
	}
	chain, teardown, err := chainSetup("checkpointedto", &params)
	require.NoError(t, err)
	defer teardown()
	chain.checkpoints = checkpoints

	for height, want := range []int32{0, 1, 1, 3, 3} {
		if height > 0 {
			_, err := chain.ProcessBlockHeader(
				&blocks[height].MsgBlock().Header, BFNone, false,
			)
			require.NoError(t, err)
		}
		require.Equal(t, want, chain.CheckpointedTo())
		for h := int32(1); h <= int32(height); h++ {
			ctx, err := chain.BlockContext(h)
			require.NoError(t, err)
			require.Equal(t, h > want, ctx.runScripts)
		}
	}
}
