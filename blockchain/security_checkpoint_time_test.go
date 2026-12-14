package blockchain

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestCheckpointTimeFloorAcceptsValidChild checks a child whose timestamp is
// below its checkpoint parent's timestamp but above the preceding median.
func TestCheckpointTimeFloorAcceptsValidChild(t *testing.T) {
	for _, withCheckpoint := range []bool{false, true} {
		name := "without_checkpoint"
		if withCheckpoint {
			name = "with_checkpoint"
		}
		t.Run(name, func(t *testing.T) {
			chain, params, tearDown := utxoCacheTestChain(
				"TestCheckpointTimeFloor" + name,
			)
			t.Cleanup(tearDown)
			genesis := btcutil.NewBlock(params.GenesisBlock)
			genesis.SetHeight(0)
			_, _, err := addBlocks(3, chain, genesis, nil)
			require.NoError(t, err)
			parent, err := chain.BlockByHeight(3)
			require.NoError(t, err)

			checkpoint, _, err := newBlock(chain, parent, nil)
			require.NoError(t, err)
			checkpoint.MsgBlock().Header.Timestamp = time.Unix(
				time.Now().Add(30*time.Minute).Unix(), 0,
			)
			require.True(t, testhelper.SolveBlock(
				&checkpoint.MsgBlock().Header,
			))
			_, orphan, err := chain.ProcessBlock(checkpoint, BFNone)
			require.NoError(t, err)
			require.False(t, orphan)

			child, _, err := newBlock(chain, checkpoint, nil)
			require.NoError(t, err)
			child.MsgBlock().Header.Timestamp =
				checkpoint.MsgBlock().Header.Timestamp.Add(-time.Second)
			require.True(t, testhelper.SolveBlock(&child.MsgBlock().Header))
			require.True(t, child.MsgBlock().Header.Timestamp.Before(
				checkpoint.MsgBlock().Header.Timestamp,
			))
			require.True(t, child.MsgBlock().Header.Timestamp.After(
				CalcPastMedianTime(chain.bestChain.Tip()),
			))

			if withCheckpoint {
				cp := chaincfg.Checkpoint{
					Height: 4, Hash: checkpoint.Hash(),
				}
				chain.checkpoints = append(chain.checkpoints, cp)
				chain.checkpointsByHeight = make(map[int32]*chaincfg.Checkpoint)
				chain.checkpointsByHeight[cp.Height] = &cp
			}
			_, orphan, err = chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			require.False(t, orphan)
		})
	}
}
