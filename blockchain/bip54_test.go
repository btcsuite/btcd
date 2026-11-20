package blockchain

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// consensusCleanupParams returns a copy of the passed chain parameters in
// which the consensus cleanup soft-fork (BIP54) is active for every block
// after the genesis block.
func consensusCleanupParams(params chaincfg.Params) *chaincfg.Params {
	deployment := &params.Deployments[chaincfg.DeploymentConsensusCleanup]
	deployment.AlwaysActiveHeight = 1

	return &params
}

// requireRuleError asserts that the passed error is a RuleError with the given
// error code, or that there is no error at all if the code is zero.
func requireRuleError(t *testing.T, err error, code ErrorCode) {
	t.Helper()

	if code == 0 {
		require.NoError(t, err)

		return
	}

	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, code, ruleErr.ErrorCode)
}

// extendFakeChain adds a node for each of the passed timestamps to the block
// index and the best chain of the passed fake chain and returns the new tip.
func extendFakeChain(chain *BlockChain, timestamps ...time.Time) *blockNode {
	tip := chain.bestChain.Tip()
	for _, timestamp := range timestamps {
		tip = newFakeNode(
			tip, vbTopBits, chain.chainParams.PowLimitBits,
			timestamp,
		)
		chain.index.AddNode(tip)
		chain.bestChain.SetTip(tip)
	}

	return tip
}

// regularTimestamps returns the given number of timestamps that are spaced ten
// minutes apart, with the first one being ten minutes after the start time.
func regularTimestamps(start time.Time, num int32) []time.Time {
	timestamps := make([]time.Time, num)
	for i := range timestamps {
		start = start.Add(10 * time.Minute)
		timestamps[i] = start
	}

	return timestamps
}

// TestBIP54TimeWarp makes sure the timestamp of the first block of a difficulty
// adjustment period is only allowed to be at most two hours earlier than the
// timestamp of the previous block.
func TestBIP54TimeWarp(t *testing.T) {
	t.Parallel()

	const blocksPerRetarget = 2016

	prevTime := time.Unix(1_800_000_000, 0)

	testCases := []struct {
		name string

		// prevHeight is the height of the block the header builds on.
		prevHeight int32

		// offset is the time that is added to the timestamp of the
		// previous block to get the timestamp of the header.
		offset time.Duration

		wantErr ErrorCode
	}{{
		name:       "first block of period, later than prev",
		prevHeight: blocksPerRetarget - 1,
		offset:     time.Second,
	}, {
		name:       "first block of period, same as prev",
		prevHeight: blocksPerRetarget - 1,
		offset:     0,
	}, {
		// The grace period of BIP94 is ten minutes, so this would be
		// rejected on testnet4.
		name:       "first block of period, beyond BIP94 grace period",
		prevHeight: blocksPerRetarget - 1,
		offset:     -(maxTimeWarpBIP94 + time.Second),
	}, {
		name:       "first block of period, exactly grace period",
		prevHeight: blocksPerRetarget - 1,
		offset:     -maxTimeWarpBIP54,
	}, {
		name:       "first block of period, beyond grace period",
		prevHeight: blocksPerRetarget - 1,
		offset:     -(maxTimeWarpBIP54 + time.Second),
		wantErr:    ErrTimewarpAttack,
	}, {
		name:       "first block of later period, beyond grace period",
		prevHeight: 5*blocksPerRetarget - 1,
		offset:     -(maxTimeWarpBIP54 + time.Second),
		wantErr:    ErrTimewarpAttack,
	}, {
		name:       "second block of period, beyond grace period",
		prevHeight: blocksPerRetarget,
		offset:     -(maxTimeWarpBIP54 + time.Second),
	}, {
		name:       "block before last of period, beyond grace period",
		prevHeight: blocksPerRetarget - 3,
		offset:     -(maxTimeWarpBIP54 + time.Second),
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			prevNode := &blockNode{
				height:    tc.prevHeight,
				timestamp: prevTime.Unix(),
			}
			header := &wire.BlockHeader{
				Timestamp: prevTime.Add(tc.offset),
			}

			err := checkBIP54Timestamps(
				header, prevNode, blocksPerRetarget,
			)
			requireRuleError(t, err, tc.wantErr)
		})
	}
}

// TestBIP54NegativeRetargetPeriod makes sure the timestamp of the last block of
// a difficulty adjustment period is not allowed to be earlier than the
// timestamp of the first block of the same period.
//
// NOTE: This test must not run in parallel, as the fake chain registers itself
// as the block clock of the deployments of the global chain parameters.
func TestBIP54NegativeRetargetPeriod(t *testing.T) {
	const blocksPerRetarget = 2016

	// We create a chain of blocks that are all spaced ten minutes apart
	// and that ends with the second to last block of the third difficulty
	// adjustment period. Because all timestamps are different, the test
	// cases below would detect if the wrong block was used as the first
	// block of a period.
	params := chaincfg.RegressionNetParams
	chain := newFakeChain(&params)
	genesisTime := params.GenesisBlock.Header.Timestamp
	tip := extendFakeChain(chain, regularTimestamps(
		genesisTime, 3*blocksPerRetarget-2,
	)...)
	require.EqualValues(t, 3*blocksPerRetarget-2, tip.height)

	// timeAt returns the timestamp of the block at the given height.
	timeAt := func(height int32) time.Time {
		return time.Unix(tip.Ancestor(height).timestamp, 0)
	}

	testCases := []struct {
		name string

		// prevHeight is the height of the block the header builds on.
		prevHeight int32

		timestamp time.Time
		wantErr   ErrorCode
	}{{
		// The first block of the very first period is the genesis
		// block.
		name:       "last block of first period, same as genesis",
		prevHeight: blocksPerRetarget - 2,
		timestamp:  genesisTime,
	}, {
		name:       "last block of first period, before genesis",
		prevHeight: blocksPerRetarget - 2,
		timestamp:  genesisTime.Add(-time.Second),
		wantErr:    ErrNegativeRetargetPeriod,
	}, {
		name:       "last block of second period, after first",
		prevHeight: 2*blocksPerRetarget - 2,
		timestamp:  timeAt(blocksPerRetarget).Add(time.Second),
	}, {
		name:       "last block of second period, same as first",
		prevHeight: 2*blocksPerRetarget - 2,
		timestamp:  timeAt(blocksPerRetarget),
	}, {
		// This timestamp is still later than the one of the last block
		// of the previous period.
		name:       "last block of second period, before first",
		prevHeight: 2*blocksPerRetarget - 2,
		timestamp:  timeAt(blocksPerRetarget).Add(-time.Second),
		wantErr:    ErrNegativeRetargetPeriod,
	}, {
		name:       "last block of third period, same as first",
		prevHeight: 3*blocksPerRetarget - 2,
		timestamp:  timeAt(2 * blocksPerRetarget),
	}, {
		name:       "last block of third period, before first",
		prevHeight: 3*blocksPerRetarget - 2,
		timestamp:  timeAt(2 * blocksPerRetarget).Add(-time.Second),
		wantErr:    ErrNegativeRetargetPeriod,
	}, {
		// Only the last block of a period is restricted, any other
		// block may be earlier than the first block of its period (as
		// long as it is later than the median time of the previous
		// blocks, which isn't checked by the function under test).
		name:       "second to last block of period, before first",
		prevHeight: 2*blocksPerRetarget - 3,
		timestamp:  timeAt(blocksPerRetarget).Add(-time.Hour),
	}, {
		name:       "second block of period, before first",
		prevHeight: blocksPerRetarget,
		timestamp:  timeAt(blocksPerRetarget).Add(-time.Hour),
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			header := &wire.BlockHeader{
				Timestamp: tc.timestamp,
			}

			err := checkBIP54Timestamps(
				header, tip.Ancestor(tc.prevHeight),
				blocksPerRetarget,
			)
			requireRuleError(t, err, tc.wantErr)
		})
	}
}

// TestBIP54HeaderContextDeployment makes sure the BIP54 block header rules are
// only enforced if the consensus cleanup deployment is active and if the
// timestamp checks aren't skipped altogether.
//
// NOTE: This test must not run in parallel, as the fake chains register
// themselves as the block clock of the deployments of the global chain
// parameters.
func TestBIP54HeaderContextDeployment(t *testing.T) {
	testCases := []struct {
		name    string
		params  *chaincfg.Params
		flags   BehaviorFlags
		wantErr ErrorCode
	}{{
		name:   "deployment not active",
		params: &chaincfg.RegressionNetParams,
	}, {
		name:    "deployment active",
		params:  consensusCleanupParams(chaincfg.RegressionNetParams),
		wantErr: ErrTimewarpAttack,
	}, {
		name:   "deployment active, fast add",
		params: consensusCleanupParams(chaincfg.RegressionNetParams),
		flags:  BFFastAdd,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Regtest has no difficulty retargeting, but still uses
			// the same difficulty adjustment period as mainnet for
			// everything else.
			chain := newFakeChain(tc.params)
			require.EqualValues(t, 2016, chain.blocksPerRetarget)

			// We create a full difficulty adjustment period where
			// the timestamp of the last block is far ahead of the
			// timestamps of all the other blocks. That allows the
			// next block to violate the timewarp rule while still
			// having a timestamp that is greater than the median
			// time of the previous blocks.
			genesisTime := tc.params.GenesisBlock.Header.Timestamp
			timestamps := regularTimestamps(
				genesisTime, chain.blocksPerRetarget-2,
			)
			tip := extendFakeChain(chain, timestamps...)
			lastTime := time.Unix(tip.timestamp, 0).Add(
				24 * time.Hour,
			)
			tip = extendFakeChain(chain, lastTime)
			require.EqualValues(
				t, chain.blocksPerRetarget-1, tip.height,
			)

			header := &wire.BlockHeader{
				Version:   vbTopBits,
				PrevBlock: tip.hash,
				Bits:      tc.params.PowLimitBits,
				Timestamp: lastTime.Add(
					-(maxTimeWarpBIP54 + time.Second),
				),
			}
			err := chain.checkBlockHeaderContext(
				header, tip, tc.flags, true,
			)
			requireRuleError(t, err, tc.wantErr)

			// A header that is within the grace period is always
			// valid.
			header.Timestamp = lastTime.Add(-maxTimeWarpBIP54)
			err = chain.checkBlockHeaderContext(
				header, tip, tc.flags, true,
			)
			require.NoError(t, err)
		})
	}
}
