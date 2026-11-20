package blockchain

import (
	"fmt"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// maxTimeWarpBIP54 is the maximum amount of time the timestamp of the
	// first block of a difficulty adjustment period is allowed to be
	// earlier than the timestamp of the last block of the previous period
	// (BIP54). This is intentionally more lenient than the ten minutes
	// that are used by BIP94.
	maxTimeWarpBIP54 = 2 * time.Hour

	// invalidTxStrippedSizeBIP54 is the size in bytes of the serialization
	// of a transaction without its witness data that makes the transaction
	// invalid (BIP54).
	invalidTxStrippedSizeBIP54 = 64
)

// isConsensusCleanupActive returns whether the consensus cleanup soft-fork
// (BIP54) is active for the block AFTER the passed node.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) isConsensusCleanupActive(prevNode *blockNode) (bool,
	error) {

	state, err := b.deploymentState(
		prevNode, chaincfg.DeploymentConsensusCleanup,
	)
	if err != nil {
		return false, err
	}

	return state == ThresholdActive, nil
}

// checkBlockHeaderContext performs the same validation checks on the block
// header as the exported CheckBlockHeaderContext function. In addition to that,
// it also enforces the block header rules of soft-forks that are deployed
// through version bits, which CheckBlockHeaderContext cannot do because the
// ChainCtx it operates on doesn't give it access to the version bits state.
//
// The flags and the skipCheckpoint boolean are passed to
// CheckBlockHeaderContext. See its documentation for how they modify the
// behavior. In addition to that, the flags modify the behavior of this function
// as follows:
//   - BFFastAdd: The BIP54 timestamp checks are not performed.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkBlockHeaderContext(header *wire.BlockHeader,
	prevNode *blockNode, flags BehaviorFlags, skipCheckpoint bool) error {

	err := CheckBlockHeaderContext(
		header, prevNode, flags, b, skipCheckpoint,
	)
	if err != nil {
		return err
	}

	// Just like the other timestamp checks, the ones of BIP54 are skipped
	// for blocks that are covered by a checkpoint.
	fastAdd := flags&BFFastAdd == BFFastAdd
	if fastAdd {
		return nil
	}

	cleanupActive, err := b.isConsensusCleanupActive(prevNode)
	if err != nil {
		return err
	}
	if !cleanupActive {
		return nil
	}

	return checkBIP54Timestamps(header, prevNode, b.blocksPerRetarget)
}

// checkBIP54Timestamps enforces the restrictions BIP54 places on the timestamp
// of a block header that builds on top of the passed previous node.
//
// NOTE: The caller is responsible for only calling this function if the
// consensus cleanup soft-fork is active for the passed header.
func checkBIP54Timestamps(header *wire.BlockHeader, prevNode HeaderCtx,
	blocksPerRetarget int32) error {

	// The height of this block is one more than the referenced previous
	// block.
	blockHeight := prevNode.Height() + 1

	// The timestamp of the first block of a difficulty adjustment period
	// must not be more than two hours earlier than the timestamp of the
	// previous block, which is the last block of the previous period. This
	// fixes the timewarp attack.
	err := assertNoTimeWarp(
		blockHeight, blocksPerRetarget, header.Timestamp,
		time.Unix(prevNode.Timestamp(), 0), maxTimeWarpBIP54,
	)
	if err != nil {
		return err
	}

	// The remaining check only applies to the last block of a difficulty
	// adjustment period.
	if blockHeight%blocksPerRetarget != blocksPerRetarget-1 {
		return nil
	}

	// The timestamp of the last block of a difficulty adjustment period
	// must not be earlier than the timestamp of the first block of the
	// same period. In other words, the duration of a period, as it is used
	// to calculate the next required difficulty, must not be negative. This
	// fixes the Murch-Zawy attack.
	//
	// The previous node is the second to last block of the period, which
	// means the first block of the period is blocksPerRetarget-2 blocks
	// before it. For the very first period that is the genesis block.
	firstNode := prevNode.RelativeAncestorCtx(blocksPerRetarget - 2)
	if firstNode == nil {
		return AssertError("unable to obtain first block of " +
			"difficulty adjustment period")
	}
	if header.Timestamp.Unix() < firstNode.Timestamp() {
		str := fmt.Sprintf("timestamp %v of the last block of the "+
			"difficulty adjustment period is before the timestamp "+
			"%v of the first block of the period", header.Timestamp,
			time.Unix(firstNode.Timestamp(), 0))
		return ruleError(ErrNegativeRetargetPeriod, str)
	}

	return nil
}

// checkBIP54Coinbase enforces the restrictions BIP54 places on the coinbase
// transaction of a block at the given height.
//
// The purpose of these restrictions is to make sure a coinbase transaction can
// never be a duplicate of an earlier coinbase transaction, even if the height
// that is serialized in its signature script as required by BIP34 collides
// with the data in the signature script of a coinbase transaction that was
// created before BIP34 activated.
//
// NOTE: The caller is responsible for only calling this function if the
// consensus cleanup soft-fork is active for the block and if the passed
// transaction is known to be a coinbase transaction, meaning it has exactly one
// input.
func checkBIP54Coinbase(coinbaseTx *wire.MsgTx, blockHeight int32) error {
	// The lock time of a transaction is the last height at which the
	// transaction is still invalid, not the first height at which it is
	// valid. The lock time that corresponds to a block is therefore the
	// height of the block minus one.
	wantLockTime := uint32(blockHeight - 1)
	if coinbaseTx.LockTime != wantLockTime {
		str := fmt.Sprintf("the coinbase transaction lock time is %d "+
			"when %d was expected for a block at height %d",
			coinbaseTx.LockTime, wantLockTime, blockHeight)
		return ruleError(ErrBadCoinbaseLockTime, str)
	}

	// A lock time is only enforced if at least one of the inputs of the
	// transaction doesn't use the maximum sequence number. Any other
	// sequence number is allowed.
	if coinbaseTx.TxIn[0].Sequence == wire.MaxTxInSequenceNum {
		str := fmt.Sprintf("the coinbase transaction input sequence "+
			"number %d disables the lock time",
			coinbaseTx.TxIn[0].Sequence)
		return ruleError(ErrBadCoinbaseSequence, str)
	}

	return nil
}

// checkBIP54TxSize enforces the restriction BIP54 places on the size of any
// transaction of a block, including the coinbase transaction.
//
// An inner node of the merkle tree of a block is the hash of the concatenation
// of its two 32 byte child hashes. A transaction that is exactly 64 bytes long
// when serialized without its witness data can therefore be confused with an
// inner node of the tree, which can be used to trick a light client into
// accepting a proof for a transaction that isn't part of a block.
//
// NOTE: The caller is responsible for only calling this function if the
// consensus cleanup soft-fork is active for the block the transaction is in.
func checkBIP54TxSize(tx *btcutil.Tx) error {
	strippedSize := tx.MsgTx().SerializeSizeStripped()
	if strippedSize == invalidTxStrippedSizeBIP54 {
		str := fmt.Sprintf("transaction %v has an invalid size of %d "+
			"bytes when serialized without witness data",
			tx.Hash(), strippedSize)
		return ruleError(ErrInvalidTxSize, str)
	}

	return nil
}
