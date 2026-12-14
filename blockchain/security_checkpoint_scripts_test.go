package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

func TestUnreachedCheckpointDoesNotSkipScripts(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(
		"TestUnreachedCheckpointDoesNotSkipScripts",
	)
	t.Cleanup(tearDown)
	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	first, _, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)
	first.MsgBlock().Transactions[0].TxOut[0].PkScript = []byte{txscript.OP_FALSE}
	first.MsgBlock().Header.MerkleRoot = calcMerkleRoot(first.MsgBlock().Transactions)
	require.True(t, testhelper.SolveBlock(&first.MsgBlock().Header))
	firstOut := testhelper.MakeSpendableOutForTx(first.MsgBlock().Transactions[0], 0)
	_, orphan, err := chain.ProcessBlock(first, BFNone)
	require.NoError(t, err)
	require.False(t, orphan)

	goodSecond, _, err := newBlock(chain, first, nil)
	require.NoError(t, err)
	checkpointBlock, _, err := newBlock(chain, goodSecond, nil)
	require.NoError(t, err)
	checkpoint := chaincfg.Checkpoint{
		Height: 3,
		Hash:   checkpointBlock.Hash(),
	}
	chain.checkpoints = []chaincfg.Checkpoint{checkpoint}
	chain.checkpointsByHeight = map[int32]*chaincfg.Checkpoint{
		checkpoint.Height: &chain.checkpoints[0],
	}

	badSecond, _, err := newBlock(chain, first, []*testhelper.SpendableOut{&firstOut})
	require.NoError(t, err)
	_, orphan, err = chain.ProcessBlock(badSecond, BFNone)
	require.False(t, orphan)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrScriptValidation, ruleErr.ErrorCode)
	require.Equal(t, int32(1), chain.BestSnapshot().Height)

	_, orphan, err = chain.ProcessBlock(goodSecond, BFNone)
	require.NoError(t, err)
	require.False(t, orphan)
	_, orphan, err = chain.ProcessBlock(checkpointBlock, BFNone)
	require.NoError(t, err)
	require.False(t, orphan)
	require.Equal(t, int32(3), chain.BestSnapshot().Height)
}
