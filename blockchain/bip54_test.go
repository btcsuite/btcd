package blockchain

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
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

// TestBIP54Coinbase makes sure the coinbase transaction of a block must be time
// locked to the height of the block.
func TestBIP54Coinbase(t *testing.T) {
	t.Parallel()

	const nonFinal = wire.MaxTxInSequenceNum - 1

	testCases := []struct {
		name        string
		blockHeight int32
		lockTime    uint32
		sequence    uint32
		wantErr     ErrorCode
	}{{
		name:        "first block",
		blockHeight: 1,
		lockTime:    0,
		sequence:    nonFinal,
	}, {
		name:        "first block, lock time is height",
		blockHeight: 1,
		lockTime:    1,
		sequence:    nonFinal,
		wantErr:     ErrBadCoinbaseLockTime,
	}, {
		name:        "first block, final sequence",
		blockHeight: 1,
		lockTime:    0,
		sequence:    wire.MaxTxInSequenceNum,
		wantErr:     ErrBadCoinbaseSequence,
	}, {
		name:        "lock time is height minus one",
		blockHeight: 500_000,
		lockTime:    499_999,
		sequence:    nonFinal,
	}, {
		// Any sequence number other than the maximum enforces the lock
		// time, so they are all allowed.
		name:        "zero sequence",
		blockHeight: 500_000,
		lockTime:    499_999,
		sequence:    0,
	}, {
		name:        "final sequence",
		blockHeight: 500_000,
		lockTime:    499_999,
		sequence:    wire.MaxTxInSequenceNum,
		wantErr:     ErrBadCoinbaseSequence,
	}, {
		name:        "lock time is zero",
		blockHeight: 500_000,
		lockTime:    0,
		sequence:    nonFinal,
		wantErr:     ErrBadCoinbaseLockTime,
	}, {
		name:        "lock time is height",
		blockHeight: 500_000,
		lockTime:    500_000,
		sequence:    nonFinal,
		wantErr:     ErrBadCoinbaseLockTime,
	}, {
		name:        "lock time is height minus two",
		blockHeight: 500_000,
		lockTime:    499_998,
		sequence:    nonFinal,
		wantErr:     ErrBadCoinbaseLockTime,
	}, {
		// The lock time is checked before the sequence number.
		name:        "wrong lock time and final sequence",
		blockHeight: 500_000,
		lockTime:    0,
		sequence:    wire.MaxTxInSequenceNum,
		wantErr:     ErrBadCoinbaseLockTime,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			coinbaseTx := testhelper.CreateCoinbaseTx(
				tc.blockHeight, 0,
			)
			coinbaseTx.LockTime = tc.lockTime
			coinbaseTx.TxIn[0].Sequence = tc.sequence

			err := checkBIP54Coinbase(coinbaseTx, tc.blockHeight)
			requireRuleError(t, err, tc.wantErr)
		})
	}
}

// bip54TestBlock creates a block that builds on top of the current tip of the
// passed chain and only contains a BIP54 compliant coinbase transaction. The
// passed function can be used to modify the transactions of the block before
// the merkle root is calculated.
func bip54TestBlock(chain *BlockChain,
	modify func(block *wire.MsgBlock)) *btcutil.Block {

	prevNode := chain.bestChain.Tip()
	blockHeight := prevNode.height + 1

	coinbaseTx := testhelper.CreateCoinbaseTx(blockHeight, 0)
	coinbaseTx.LockTime = uint32(blockHeight - 1)
	coinbaseTx.TxIn[0].Sequence = wire.MaxTxInSequenceNum - 1

	block := &wire.MsgBlock{
		Header: wire.BlockHeader{
			Version:   vbTopBits,
			PrevBlock: prevNode.hash,
			Bits:      chain.chainParams.PowLimitBits,
			Timestamp: time.Unix(prevNode.timestamp+1, 0),
		},
		Transactions: []*wire.MsgTx{coinbaseTx},
	}
	if modify != nil {
		modify(block)
	}
	block.Header.MerkleRoot = calcMerkleRoot(block.Transactions)

	return btcutil.NewBlock(block)
}

// TestBIP54BlockContextCoinbase makes sure the BIP54 coinbase rules are only
// enforced as part of the block validation if the consensus cleanup deployment
// is active.
//
// NOTE: This test must not run in parallel, as the fake chains register
// themselves as the block clock of the deployments of the global chain
// parameters.
func TestBIP54BlockContextCoinbase(t *testing.T) {
	activeParams := consensusCleanupParams(chaincfg.RegressionNetParams)

	testCases := []struct {
		name    string
		params  *chaincfg.Params
		modify  func(block *wire.MsgBlock)
		wantErr ErrorCode
	}{{
		name:   "active, compliant coinbase",
		params: activeParams,
	}, {
		name:   "active, lock time too low",
		params: activeParams,
		modify: func(block *wire.MsgBlock) {
			block.Transactions[0].LockTime = 0
		},
		wantErr: ErrBadCoinbaseLockTime,
	}, {
		// A lock time that is too high is already rejected by the
		// existing rule that all transactions of a block must be
		// finalized, since BIP54 requires the lock time to be enforced.
		name:   "active, lock time too high",
		params: activeParams,
		modify: func(block *wire.MsgBlock) {
			block.Transactions[0].LockTime = 2
		},
		wantErr: ErrUnfinalizedTx,
	}, {
		name:   "active, final sequence",
		params: activeParams,
		modify: func(block *wire.MsgBlock) {
			txIn := block.Transactions[0].TxIn[0]
			txIn.Sequence = wire.MaxTxInSequenceNum
		},
		wantErr: ErrBadCoinbaseSequence,
	}, {
		// A final sequence number disables the lock time, so without
		// BIP54 any lock time is allowed in the coinbase transaction.
		name:   "not active, non-compliant coinbase",
		params: &chaincfg.RegressionNetParams,
		modify: func(block *wire.MsgBlock) {
			block.Transactions[0].LockTime = 2
			txIn := block.Transactions[0].TxIn[0]
			txIn.Sequence = wire.MaxTxInSequenceNum
		},
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// The block we test is the one at height two, as that
			// is the first height for which the required lock time
			// of one differs from the default value of zero.
			chain := newFakeChain(tc.params)
			genesisTime := tc.params.GenesisBlock.Header.Timestamp
			tip := extendFakeChain(
				chain, regularTimestamps(genesisTime, 1)...,
			)
			require.EqualValues(t, 1, tip.height)
			block := bip54TestBlock(chain, tc.modify)

			err := chain.checkBlockContext(
				block, chain.bestChain.Tip(), BFNone,
			)
			requireRuleError(t, err, tc.wantErr)
		})
	}
}

// strippedSizeTx returns a transaction with a single input that has the given
// size in bytes when it is serialized without its witness data.
func strippedSizeTx(t *testing.T, strippedSize int) *wire.MsgTx {
	t.Helper()

	// A transaction with one input and no outputs has a size of 51 bytes
	// if the signature script is empty. An output with an empty public key
	// script adds another 9 bytes.
	const (
		noOutputSize = 51
		outputSize   = 9
	)
	require.GreaterOrEqual(t, strippedSize, noOutputSize)

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{0x01}},
		Sequence:         wire.MaxTxInSequenceNum,
	})

	// We only add an output if there is enough room for it and use the
	// script of either the output or the input to get to the exact size.
	padding := func(size int) []byte {
		return bytes.Repeat([]byte{txscript.OP_TRUE}, size)
	}
	if strippedSize >= noOutputSize+outputSize {
		tx.AddTxOut(&wire.TxOut{
			PkScript: padding(
				strippedSize - noOutputSize - outputSize,
			),
		})
	} else {
		tx.TxIn[0].SignatureScript = padding(
			strippedSize - noOutputSize,
		)
	}
	require.Equal(t, strippedSize, tx.SerializeSizeStripped())

	return tx
}

// TestBIP54TxSize makes sure a transaction is invalid if its size is exactly
// 64 bytes when serialized without its witness data.
func TestBIP54TxSize(t *testing.T) {
	t.Parallel()

	witness := wire.TxWitness{{0x01, 0x02, 0x03}}

	testCases := []struct {
		name         string
		strippedSize int
		witness      wire.TxWitness

		// fullSize is the expected size of the transaction with its
		// witness data, which is only asserted if it is set.
		fullSize int

		wantErr ErrorCode
	}{{
		name:         "one input and one output without scripts",
		strippedSize: 60,
	}, {
		name:         "63 bytes",
		strippedSize: 63,
	}, {
		name:         "64 bytes",
		strippedSize: 64,
		wantErr:      ErrInvalidTxSize,
	}, {
		name:         "65 bytes",
		strippedSize: 65,
	}, {
		// Adding a witness to a transaction doesn't make it valid.
		name:         "64 bytes without witness",
		strippedSize: 64,
		witness:      witness,
		wantErr:      ErrInvalidTxSize,
	}, {
		name:         "63 bytes without witness",
		strippedSize: 63,
		witness:      witness,
	}, {
		// Only the size without the witness data matters, so a
		// transaction that is exactly 64 bytes with its witness data
		// is valid.
		name:         "64 bytes with witness",
		strippedSize: 58,
		witness:      wire.TxWitness{{0x01, 0x02}},
		fullSize:     64,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tx := strippedSizeTx(t, tc.strippedSize)
			tx.TxIn[0].Witness = tc.witness
			if tc.fullSize != 0 {
				fullSize := tx.SerializeSize()
				require.Equal(t, tc.fullSize, fullSize)
			}

			err := checkBIP54TxSize(btcutil.NewTx(tx))
			requireRuleError(t, err, tc.wantErr)
		})
	}
}

// TestBIP54BlockContextTxSize makes sure the BIP54 transaction size rule is
// only enforced as part of the block validation if the consensus cleanup
// deployment is active, and that it applies to all transactions of a block.
//
// NOTE: This test must not run in parallel, as the fake chains register
// themselves as the block clock of the deployments of the global chain
// parameters.
func TestBIP54BlockContextTxSize(t *testing.T) {
	activeParams := consensusCleanupParams(chaincfg.RegressionNetParams)

	// addTx returns a function that adds a transaction with the given size
	// to the end of a block.
	addTx := func(strippedSize int) func(*wire.MsgBlock) {
		return func(block *wire.MsgBlock) {
			block.Transactions = append(
				block.Transactions,
				strippedSizeTx(t, strippedSize),
			)
		}
	}

	testCases := []struct {
		name    string
		params  *chaincfg.Params
		modify  func(block *wire.MsgBlock)
		wantErr ErrorCode
	}{{
		name:   "active, 63 byte transaction",
		params: activeParams,
		modify: addTx(63),
	}, {
		name:    "active, 64 byte transaction",
		params:  activeParams,
		modify:  addTx(64),
		wantErr: ErrInvalidTxSize,
	}, {
		name:   "active, 65 byte transaction",
		params: activeParams,
		modify: addTx(65),
	}, {
		name:   "active, 64 byte transaction is not the first one",
		params: activeParams,
		modify: func(block *wire.MsgBlock) {
			addTx(65)(block)
			addTx(64)(block)
			addTx(63)(block)
		},
		wantErr: ErrInvalidTxSize,
	}, {
		name:   "active, 64 byte coinbase transaction",
		params: activeParams,
		modify: func(block *wire.MsgBlock) {
			// The coinbase transaction of the first block has a
			// two byte signature script, which leaves two bytes
			// for the public key script.
			coinbaseTx := block.Transactions[0]
			coinbaseTx.TxOut[0].PkScript = []byte{
				txscript.OP_TRUE, txscript.OP_TRUE,
			}
		},
		wantErr: ErrInvalidTxSize,
	}, {
		name:   "not active, 64 byte transaction",
		params: &chaincfg.RegressionNetParams,
		modify: addTx(64),
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			chain := newFakeChain(tc.params)
			block := bip54TestBlock(chain, tc.modify)

			err := chain.checkBlockContext(
				block, chain.bestChain.Tip(), BFNone,
			)
			requireRuleError(t, err, tc.wantErr)
		})
	}
}
