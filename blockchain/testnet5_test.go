package blockchain

import (
	"math/big"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestTestNet5GenesisProofOfWork makes sure the genesis block of testnet5
// satisfies the proof of work rules of the network.
func TestTestNet5GenesisProofOfWork(t *testing.T) {
	t.Parallel()

	params := &chaincfg.TestNet5Params
	header := &params.GenesisBlock.Header

	// The compact form of the proof of work limit must expand to exactly
	// the limit itself. Otherwise a target that is clamped to the limit
	// would result in a different compact form than the limit.
	require.Zero(t, CompactToBig(params.PowLimitBits).Cmp(params.PowLimit))
	require.Equal(t, params.PowLimitBits, BigToCompact(params.PowLimit))

	// The genesis block is mined at the minimum difficulty.
	require.Equal(t, params.PowLimitBits, header.Bits)
	require.NoError(t, checkProofOfWork(header, params.PowLimit, BFNone))
}

// TestTestNet5ProofOfWorkLimit makes sure the minimum difficulty of testnet5
// is enforced, which is a lot higher than the one of testnet4.
func TestTestNet5ProofOfWorkLimit(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		bits      uint32
		wantErrT4 ErrorCode
		wantErrT5 ErrorCode
	}{{
		// A difficulty of one is the minimum difficulty of testnet4.
		name:      "testnet4 minimum difficulty",
		bits:      0x1d00ffff,
		wantErrT5: ErrUnexpectedDifficulty,
	}, {
		name:      "just below testnet5 minimum difficulty",
		bits:      0x1a100000,
		wantErrT5: ErrUnexpectedDifficulty,
	}, {
		name: "testnet5 minimum difficulty",
		bits: 0x1a0fffff,
	}, {
		name: "just above testnet5 minimum difficulty",
		bits: 0x1a0ffffe,
	}, {
		name: "high difficulty",
		bits: 0x1903a30c,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// We only want to check that the claimed difficulty is
			// within the allowed range, not that the hash of the
			// header satisfies it.
			header := &wire.BlockHeader{Bits: tc.bits}

			err := checkProofOfWork(
				header, chaincfg.TestNet4Params.PowLimit,
				BFNoPoWCheck,
			)
			requireRuleError(t, err, tc.wantErrT4)

			err = checkProofOfWork(
				header, chaincfg.TestNet5Params.PowLimit,
				BFNoPoWCheck,
			)
			requireRuleError(t, err, tc.wantErrT5)
		})
	}
}

// TestTestNet5NoMinDifficultyException makes sure testnet5 doesn't allow a
// block to be mined at the minimum difficulty if more than 20 minutes have
// passed since the previous block, which is allowed on testnet3 and testnet4.
func TestTestNet5NoMinDifficultyException(t *testing.T) {
	t.Parallel()

	// highDifficultyBits is a difficulty that is higher than the minimum
	// difficulty of all networks.
	const highDifficultyBits = 0x1903a30c

	testCases := []struct {
		name string

		params *chaincfg.Params

		// sinceLastBlock is the time that has passed between the
		// previous block and the new block.
		sinceLastBlock time.Duration

		wantBits uint32
	}{{
		name:           "testnet3, 20 minutes",
		params:         &chaincfg.TestNet3Params,
		sinceLastBlock: 20 * time.Minute,
		wantBits:       highDifficultyBits,
	}, {
		name:           "testnet3, more than 20 minutes",
		params:         &chaincfg.TestNet3Params,
		sinceLastBlock: 20*time.Minute + time.Second,
		wantBits:       chaincfg.TestNet3Params.PowLimitBits,
	}, {
		name:           "testnet4, 20 minutes",
		params:         &chaincfg.TestNet4Params,
		sinceLastBlock: 20 * time.Minute,
		wantBits:       highDifficultyBits,
	}, {
		name:           "testnet4, more than 20 minutes",
		params:         &chaincfg.TestNet4Params,
		sinceLastBlock: 20*time.Minute + time.Second,
		wantBits:       chaincfg.TestNet4Params.PowLimitBits,
	}, {
		name:           "testnet5, 20 minutes",
		params:         &chaincfg.TestNet5Params,
		sinceLastBlock: 20 * time.Minute,
		wantBits:       highDifficultyBits,
	}, {
		name:           "testnet5, more than 20 minutes",
		params:         &chaincfg.TestNet5Params,
		sinceLastBlock: 20*time.Minute + time.Second,
		wantBits:       highDifficultyBits,
	}, {
		name:           "testnet5, one week",
		params:         &chaincfg.TestNet5Params,
		sinceLastBlock: 7 * 24 * time.Hour,
		wantBits:       highDifficultyBits,
	}, {
		// This is the reference for the behavior of testnet5.
		name:           "mainnet, more than 20 minutes",
		params:         &chaincfg.MainNetParams,
		sinceLastBlock: 20*time.Minute + time.Second,
		wantBits:       highDifficultyBits,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// The previous block is the first block after the
			// genesis block, so the new block is not the first
			// block of a difficulty adjustment period.
			genesisNode := newBlockNode(
				&tc.params.GenesisBlock.Header, nil,
			)
			lastTime := time.Unix(genesisNode.timestamp, 0).Add(
				10 * time.Minute,
			)
			lastNode := newFakeNode(
				genesisNode, vbTopBits, highDifficultyBits,
				lastTime,
			)

			bits, err := calcNextRequiredDifficulty(
				lastNode, lastTime.Add(tc.sinceLastBlock),
				stubChainCtx{params: tc.params},
			)
			require.NoError(t, err)
			require.Equal(t, tc.wantBits, bits)
		})
	}
}

// TestTestNet5DifficultyRetarget makes sure the difficulty of testnet5 is
// adjusted at the end of a difficulty adjustment period in the same way as it
// is on mainnet, and that it never drops below the minimum difficulty of the
// network.
func TestTestNet5DifficultyRetarget(t *testing.T) {
	t.Parallel()

	params := &chaincfg.TestNet5Params
	chainCtx := stubChainCtx{params: params}
	blocksPerRetarget := chainCtx.BlocksPerRetarget()
	require.EqualValues(t, 2016, blocksPerRetarget)

	testCases := []struct {
		name string

		// firstBits is the difficulty of the first block of the period
		// and lastBits is the one of all the other blocks. On testnet5
		// these are always the same in a valid chain, but using
		// different values allows us to tell which one a retarget is
		// based on.
		firstBits uint32
		lastBits  uint32

		// blockInterval is the time between two blocks of the period.
		blockInterval time.Duration

		wantBits uint32
	}{{
		name:          "target block interval",
		firstBits:     0x1903a30c,
		lastBits:      0x1903a30c,
		blockInterval: 10 * time.Minute,
		wantBits:      0x1903a295,
	}, {
		// The difficulty can't drop below the minimum difficulty.
		name:          "minimum difficulty, slow blocks",
		firstBits:     params.PowLimitBits,
		lastBits:      params.PowLimitBits,
		blockInterval: 20 * time.Minute,
		wantBits:      params.PowLimitBits,
	}, {
		// The difficulty increases by a factor of at most four.
		name:          "minimum difficulty, fast blocks",
		firstBits:     params.PowLimitBits,
		lastBits:      params.PowLimitBits,
		blockInterval: time.Minute,
		wantBits:      0x1a03ffff,
	}, {
		// On testnet4 the new difficulty is based on the difficulty of
		// the first block of the period (BIP94), as the other blocks
		// can use the minimum difficulty exception. Testnet5 uses the
		// difficulty of the last block, like mainnet.
		name:          "based on last block of period",
		firstBits:     params.PowLimitBits,
		lastBits:      0x1903a30c,
		blockInterval: 10 * time.Minute,
		wantBits:      0x1903a295,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Create a full difficulty adjustment period.
			node := newBlockNode(&params.GenesisBlock.Header, nil)
			node.bits = tc.firstBits
			for i := int32(1); i < blocksPerRetarget; i++ {
				timestamp := time.Unix(node.timestamp, 0).Add(
					tc.blockInterval,
				)
				node = newFakeNode(
					node, vbTopBits, tc.lastBits, timestamp,
				)
			}
			require.Equal(t, blocksPerRetarget-1, node.height)

			newBlockTime := time.Unix(node.timestamp, 0).Add(
				tc.blockInterval,
			)
			bits, err := calcNextRequiredDifficulty(
				node, newBlockTime, chainCtx,
			)
			require.NoError(t, err)
			require.Equalf(
				t, tc.wantBits, bits, "got %08x, want %08x",
				bits, tc.wantBits,
			)

			// The result must be exactly the same as on mainnet,
			// unless it is limited by the minimum difficulty, which
			// is lower on mainnet.
			mainNetBits, err := calcNextRequiredDifficulty(
				node, newBlockTime, stubChainCtx{
					params: &chaincfg.MainNetParams,
				},
			)
			require.NoError(t, err)

			mainNetTarget := CompactToBig(mainNetBits)
			if mainNetTarget.Cmp(params.PowLimit) > 0 {
				require.Equal(t, params.PowLimitBits, bits)
			} else {
				require.Equal(t, mainNetBits, bits)
			}
		})
	}

	// The new target of the first test case above is slightly lower than
	// the old one, as the duration of a period is measured between its
	// first and last block, which is one block interval less than 2016
	// intervals.
	oldTarget := CompactToBig(0x1903a30c)
	newTarget := CompactToBig(0x1903a295)
	wantTarget := new(big.Int).Mul(oldTarget, big.NewInt(2015))
	wantTarget.Div(wantTarget, big.NewInt(2016))
	require.Equal(t, BigToCompact(wantTarget), BigToCompact(newTarget))
}

// TestTestNet5ConsensusRules makes sure all soft-forks, including the consensus
// cleanup (BIP54), are enforced on testnet5 from the first block after the
// genesis block, and that the rules of BIP94 are not.
//
// NOTE: This test must not run in parallel, as the fake chains register
// themselves as the block clock of the deployments of the global chain
// parameters.
func TestTestNet5ConsensusRules(t *testing.T) {
	params := &chaincfg.TestNet5Params
	chain := newFakeChain(params)
	genesisNode := chain.bestChain.Tip()

	// The buried deployments are active from the first block.
	require.EqualValues(t, 1, params.BIP0034Height)
	require.EqualValues(t, 1, params.BIP0065Height)
	require.EqualValues(t, 1, params.BIP0066Height)

	// So are the ones that are tracked through version bits.
	for _, id := range []uint32{
		chaincfg.DeploymentCSV, chaincfg.DeploymentSegwit,
		chaincfg.DeploymentTaproot,
		chaincfg.DeploymentConsensusCleanup,
	} {
		state, err := chain.deploymentState(genesisNode, id)
		require.NoError(t, err)
		require.Equal(t, ThresholdActive, state, id)
	}

	// The consensus cleanup is the difference to testnet4, where it is not
	// active.
	cleanupActive, err := chain.isConsensusCleanupActive(genesisNode)
	require.NoError(t, err)
	require.True(t, cleanupActive)

	testNet4Chain := newFakeChain(&chaincfg.TestNet4Params)
	cleanupActive, err = testNet4Chain.isConsensusCleanupActive(
		testNet4Chain.bestChain.Tip(),
	)
	require.NoError(t, err)
	require.False(t, cleanupActive)

	// None of the active deployments is signaled in the version of new
	// blocks.
	version, err := chain.calcNextBlockVersion(genesisNode)
	require.NoError(t, err)
	require.EqualValues(t, vbTopBits, version)

	// We now create all but the last block of the first difficulty
	// adjustment period at the minimum difficulty, with the timestamps
	// being the target block interval apart.
	genesisTime := params.GenesisBlock.Header.Timestamp
	tip := extendFakeChain(chain, regularTimestamps(
		genesisTime, chain.blocksPerRetarget-2,
	)...)

	// newHeader returns a header with the given timestamp that builds on
	// top of the passed node and uses the required difficulty.
	newHeader := func(prevNode *blockNode,
		timestamp time.Time) *wire.BlockHeader {

		bits, err := calcNextRequiredDifficulty(
			prevNode, timestamp, chain,
		)
		require.NoError(t, err)

		return &wire.BlockHeader{
			Version:   vbTopBits,
			PrevBlock: prevNode.hash,
			Bits:      bits,
			Timestamp: timestamp,
		}
	}

	// The last block of the period must not be earlier than the first
	// block of the period, which is the genesis block (BIP54). This is
	// only possible if the timestamps of the blocks in between are not
	// much later than the one of the genesis block, so we use a separate
	// chain for this check.
	shortChain := newFakeChain(params)
	shortTimestamps := make([]time.Time, chain.blocksPerRetarget-2)
	for i := range shortTimestamps {
		shortTimestamps[i] = genesisTime.Add(time.Second)
	}
	shortTip := extendFakeChain(shortChain, shortTimestamps...)
	// The median time of the previous blocks is one second after the
	// genesis block, so a block needs to be at least two seconds after it.
	header := newHeader(shortTip, genesisTime.Add(2*time.Second))
	err = shortChain.checkBlockHeaderContext(header, shortTip, BFNone, true)
	require.NoError(t, err)

	// A timestamp before the genesis block would violate the median time
	// rule before the BIP54 rule, so we check the latter directly.
	header = newHeader(shortTip, genesisTime.Add(-time.Second))
	err = checkBIP54Timestamps(
		header, shortTip, shortChain.blocksPerRetarget,
	)
	requireRuleError(t, err, ErrNegativeRetargetPeriod)

	// Back on the main chain of this test, the last block of the period is
	// far ahead of the blocks before it.
	lastTime := time.Unix(tip.timestamp, 0).Add(24 * time.Hour)
	header = newHeader(tip, lastTime)
	err = chain.checkBlockHeaderContext(header, tip, BFNone, true)
	require.NoError(t, err)
	tip = extendFakeChain(chain, lastTime)
	require.Equal(t, chain.blocksPerRetarget-1, tip.height)

	// The first block of the next period is allowed to be more than ten
	// minutes earlier than the previous block, which would be a violation
	// of BIP94 on testnet4.
	header = newHeader(tip, lastTime.Add(-(maxTimeWarpBIP94 + time.Second)))
	err = chain.checkBlockHeaderContext(header, tip, BFNone, true)
	require.NoError(t, err)

	// It is allowed to be exactly two hours earlier.
	header = newHeader(tip, lastTime.Add(-maxTimeWarpBIP54))
	err = chain.checkBlockHeaderContext(header, tip, BFNone, true)
	require.NoError(t, err)

	// But not more than that (BIP54).
	header = newHeader(tip, lastTime.Add(-(maxTimeWarpBIP54 + time.Second)))
	err = chain.checkBlockHeaderContext(header, tip, BFNone, true)
	requireRuleError(t, err, ErrTimewarpAttack)

	// The difficulty of that block is the result of a regular retarget.
	// The first period took one day longer than the two weeks it should
	// have taken, so the difficulty can't increase and stays at the
	// minimum.
	require.Equal(t, params.PowLimitBits, header.Bits)

	// A coinbase transaction that isn't time locked to the block height is
	// rejected in the very first block.
	firstBlockChain := newFakeChain(params)
	block := bip54TestBlock(firstBlockChain, func(block *wire.MsgBlock) {
		txIn := block.Transactions[0].TxIn[0]
		txIn.Sequence = wire.MaxTxInSequenceNum
	})
	err = firstBlockChain.checkBlockContext(
		block, firstBlockChain.bestChain.Tip(), BFNone,
	)
	requireRuleError(t, err, ErrBadCoinbaseSequence)

	// While a time locked one is accepted.
	block = bip54TestBlock(firstBlockChain, nil)
	err = firstBlockChain.checkBlockContext(
		block, firstBlockChain.bestChain.Tip(), BFNone,
	)
	require.NoError(t, err)
}
