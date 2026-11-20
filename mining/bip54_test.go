package mining

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// emptyTxSource is a transaction source that doesn't have any transactions.
type emptyTxSource struct{}

// LastUpdated returns the last time a transaction was added to or removed from
// the source pool.
//
// NOTE: This is part of the TxSource interface.
func (emptyTxSource) LastUpdated() time.Time {
	return time.Time{}
}

// MiningDescs returns a slice of mining descriptors for all the transactions in
// the source pool.
//
// NOTE: This is part of the TxSource interface.
func (emptyTxSource) MiningDescs() []*TxDesc {
	return nil
}

// HaveTransaction returns whether or not the passed transaction hash exists in
// the source pool.
//
// NOTE: This is part of the TxSource interface.
func (emptyTxSource) HaveTransaction(*chainhash.Hash) bool {
	return false
}

// newTestGenerator creates a block template generator on top of a new chain
// with the passed parameters that only consists of the genesis block.
func newTestGenerator(t *testing.T, params *chaincfg.Params) (
	*BlkTmplGenerator, *blockchain.BlockChain) {

	t.Helper()

	db, err := database.Create("ffldb", t.TempDir(), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	timeSource := blockchain.NewMedianTime()
	chain, err := blockchain.New(&blockchain.Config{
		DB:          db,
		ChainParams: params,
		TimeSource:  timeSource,
		SigCache:    txscript.NewSigCache(100),
	})
	require.NoError(t, err)

	policy := &Policy{
		BlockMaxWeight: blockchain.MaxBlockWeight,
		BlockMaxSize:   blockchain.MaxBlockBaseSize,
	}

	return NewBlkTmplGenerator(
		policy, params, emptyTxSource{}, chain, timeSource, nil, nil,
	), chain
}

// solveBlock finds a nonce that makes the hash of the passed block header
// satisfy its target difficulty. This is only feasible for networks with a
// very low minimum difficulty, such as regtest.
func solveBlock(t *testing.T, header *wire.BlockHeader) {
	t.Helper()

	target := blockchain.CompactToBig(header.Bits)
	for nonce := uint32(0); nonce < 1<<24; nonce++ {
		header.Nonce = nonce
		hash := header.BlockHash()
		if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
			return
		}
	}

	require.Fail(t, "unable to solve block")
}

// TestBlockTemplateBIP54Coinbase makes sure the coinbase transaction of a block
// template is time locked to the height of the block if, and only if, the
// consensus cleanup deployment is active.
//
// NOTE: This test must not run in parallel, as the chains register themselves
// as the block clock of the deployments of the global chain parameters.
func TestBlockTemplateBIP54Coinbase(t *testing.T) {
	const numBlocks = 20

	const cleanup = chaincfg.DeploymentConsensusCleanup

	activeParams := chaincfg.RegressionNetParams
	activeParams.Deployments[cleanup].AlwaysActiveHeight = 1

	inactiveParams := chaincfg.RegressionNetParams

	testCases := []struct {
		name       string
		params     *chaincfg.Params
		timeLocked bool
	}{{
		name:       "consensus cleanup active",
		params:     &activeParams,
		timeLocked: true,
	}, {
		name:       "consensus cleanup not active",
		params:     &inactiveParams,
		timeLocked: false,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			generator, chain := newTestGenerator(t, tc.params)

			for height := int32(1); height <= numBlocks; height++ {
				// Creating a template also makes sure it would
				// be accepted by the chain, so this would fail
				// if the coinbase transaction didn't follow
				// the rules that are active for the chain.
				template, err := generator.NewBlockTemplate(nil)
				require.NoError(t, err)
				require.Equal(t, height, template.Height)

				coinbaseTx := template.Block.Transactions[0]
				wantLockTime := uint32(0)
				wantSequence := uint32(wire.MaxTxInSequenceNum)
				if tc.timeLocked {
					wantLockTime = uint32(height - 1)
					wantSequence--
				}
				require.Equal(
					t, wantLockTime, coinbaseTx.LockTime,
				)
				require.Equal(
					t, wantSequence,
					coinbaseTx.TxIn[0].Sequence,
				)

				// Changing the extra nonce, as the CPU miner
				// does it, must not affect the time lock.
				err = generator.UpdateExtraNonce(
					template.Block, height, uint64(height),
				)
				require.NoError(t, err)
				require.Equal(
					t, wantLockTime, coinbaseTx.LockTime,
				)
				require.Equal(
					t, wantSequence,
					coinbaseTx.TxIn[0].Sequence,
				)

				// The solved block must be accepted as the new
				// tip of the chain.
				solveBlock(t, &template.Block.Header)
				block := btcutil.NewBlock(template.Block)
				isMainChain, isOrphan, err := chain.
					ProcessBlock(block, blockchain.BFNone)
				require.NoError(t, err)
				require.True(t, isMainChain)
				require.False(t, isOrphan)
				require.Equal(
					t, height, chain.BestSnapshot().Height,
				)
			}
		})
	}
}
