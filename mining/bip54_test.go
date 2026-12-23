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

// fixedTimeSource is a time source that always returns the same time.
type fixedTimeSource struct {
	now time.Time
}

// AdjustedTime returns the fixed time of the time source.
//
// NOTE: This is part of the blockchain.MedianTimeSource interface.
func (f *fixedTimeSource) AdjustedTime() time.Time {
	return f.now
}

// AddTimeSample does nothing as the time of the time source is fixed.
//
// NOTE: This is part of the blockchain.MedianTimeSource interface.
func (f *fixedTimeSource) AddTimeSample(string, time.Time) {}

// Offset returns zero as the time of the time source is fixed.
//
// NOTE: This is part of the blockchain.MedianTimeSource interface.
func (f *fixedTimeSource) Offset() time.Duration {
	return 0
}

// newTestGenerator creates a block template generator on top of a new chain
// with the passed parameters that only consists of the genesis block. Both the
// chain and the generator use the current time as their fixed time.
func newTestGenerator(t *testing.T, params *chaincfg.Params) (
	*BlkTmplGenerator, *blockchain.BlockChain) {

	t.Helper()

	db, err := database.Create("ffldb", t.TempDir(), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	timeSource := &fixedTimeSource{now: time.Unix(time.Now().Unix(), 0)}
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

// mineBlock solves the block of the passed template and makes sure it is
// accepted as the new tip of the passed chain.
func mineBlock(t *testing.T, chain *blockchain.BlockChain,
	template *BlockTemplate) {

	t.Helper()

	solveBlock(t, &template.Block.Header)
	block := btcutil.NewBlock(template.Block)
	isMainChain, isOrphan, err := chain.ProcessBlock(
		block, blockchain.BFNone,
	)
	require.NoError(t, err)
	require.True(t, isMainChain)
	require.False(t, isOrphan)
	require.Equal(t, template.Height, chain.BestSnapshot().Height)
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
				mineBlock(t, chain, template)
			}
		})
	}
}

// TestBlockTemplateBIP54MinTime makes sure the timestamp of a block template
// satisfies the timestamp rules of BIP54 if the consensus cleanup deployment
// is active, even if that requires a timestamp that is later than both the
// current time and the median time of the previous blocks.
//
// NOTE: This test must not run in parallel, as the chains register themselves
// as the block clock of the deployments of the global chain parameters.
func TestBlockTemplateBIP54MinTime(t *testing.T) {
	const (
		cleanup = chaincfg.DeploymentConsensusCleanup

		// blocksPerRetarget is the number of blocks of a difficulty
		// adjustment period that we use to keep the chain short.
		blocksPerRetarget = 20

		// firstBlockOffset is how far ahead of the current time the
		// timestamp of the first block of the second period is. This
		// must be less than the two hours a block is allowed to be
		// ahead of the current time.
		firstBlockOffset = 100 * time.Minute
	)

	// Regtest doesn't retarget the difficulty, so a shorter adjustment
	// period only affects the heights the timestamp rules apply to.
	inactiveParams := chaincfg.RegressionNetParams
	inactiveParams.TargetTimespan = blocksPerRetarget *
		inactiveParams.TargetTimePerBlock

	activeParams := inactiveParams
	activeParams.Deployments[cleanup].AlwaysActiveHeight = 1

	testCases := []struct {
		name   string
		params *chaincfg.Params
		active bool
	}{{
		name:   "consensus cleanup active",
		params: &activeParams,
		active: true,
	}, {
		name:   "consensus cleanup not active",
		params: &inactiveParams,
		active: false,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			generator, chain := newTestGenerator(t, tc.params)
			now := generator.timeSource.AdjustedTime()
			firstBlockTime := now.Add(firstBlockOffset)

			// We mine all blocks of the first two periods, except
			// for the very last one. The first block of the second
			// period gets a timestamp that is far ahead of the
			// current time.
			const lastHeight = 2*blocksPerRetarget - 1
			for height := 1; height < lastHeight; height++ {
				template, err := generator.NewBlockTemplate(nil)
				require.NoError(t, err)

				header := &template.Block.Header
				if height == blocksPerRetarget {
					header.Timestamp = firstBlockTime
				}
				require.Equal(
					t, height == blocksPerRetarget,
					header.Timestamp.Equal(firstBlockTime),
				)

				mineBlock(t, chain, template)
			}

			// Only a single block is far ahead, so the median time
			// of the previous blocks is still way behind it.
			best := chain.BestSnapshot()
			medianMinTime := MinimumMedianTime(best)
			require.True(t, medianMinTime.Before(firstBlockTime))

			// The last block of the second period must not be
			// earlier than the first one if BIP54 is active.
			wantTime := medianMinTime
			if tc.active {
				wantTime = firstBlockTime
			}

			template, err := generator.NewBlockTemplate(nil)
			require.NoError(t, err)
			require.EqualValues(t, lastHeight, template.Height)

			header := &template.Block.Header
			require.Equal(t, wantTime, header.Timestamp)

			// Updating the time of an existing template must lead
			// to the same result.
			header.Timestamp = time.Time{}
			require.NoError(
				t, generator.UpdateBlockTime(template.Block),
			)
			require.Equal(t, wantTime, header.Timestamp)

			mineBlock(t, chain, template)
		})
	}
}
