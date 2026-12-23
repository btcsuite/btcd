package blockchain

import (
	"fmt"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// MaxTxLegacySigOps is the maximum number of legacy signature
	// operations that can potentially be executed when validating the
	// inputs of a single transaction (BIP54).
	MaxTxLegacySigOps = 2500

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

// calcBIP54MinTimestamp returns the earliest timestamp that satisfies the
// restrictions BIP54 places on the timestamp of a block that builds on top of
// the passed previous node. The zero time is returned if the timestamp of that
// block isn't restricted by BIP54.
//
// This is the counterpart of checkBIP54Timestamps that is used when creating a
// block instead of validating it.
func calcBIP54MinTimestamp(prevNode HeaderCtx,
	blocksPerRetarget int32) (time.Time, error) {

	blockHeight := prevNode.Height() + 1

	switch blockHeight % blocksPerRetarget {
	// The first block of a difficulty adjustment period must not be more
	// than two hours earlier than the previous block.
	case 0:
		prevTime := time.Unix(prevNode.Timestamp(), 0)

		return prevTime.Add(-maxTimeWarpBIP54), nil

	// The last block of a difficulty adjustment period must not be earlier
	// than the first block of the same period.
	case blocksPerRetarget - 1:
		firstNode := prevNode.RelativeAncestorCtx(blocksPerRetarget - 2)
		if firstNode == nil {
			return time.Time{}, AssertError("unable to obtain " +
				"first block of difficulty adjustment period")
		}

		return time.Unix(firstNode.Timestamp(), 0), nil

	default:
		return time.Time{}, nil
	}
}

// CalcNextBlockMinTime returns the earliest timestamp a block that extends the
// current best chain is allowed to have. That is one second after the median
// time of the last several blocks or, if the consensus cleanup soft-fork is
// active and it is later than that, the earliest timestamp that is allowed by
// the timestamp rules of BIP54.
//
// This function is safe for concurrent access.
func (b *BlockChain) CalcNextBlockMinTime() (time.Time, error) {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	tip := b.bestChain.Tip()
	minTime := CalcPastMedianTime(tip).Add(time.Second)

	cleanupActive, err := b.isConsensusCleanupActive(tip)
	if err != nil {
		return time.Time{}, err
	}
	if !cleanupActive {
		return minTime, nil
	}

	bip54MinTime, err := calcBIP54MinTimestamp(tip, b.blocksPerRetarget)
	if err != nil {
		return time.Time{}, err
	}
	if bip54MinTime.After(minTime) {
		minTime = bip54MinTime
	}

	return minTime, nil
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

// CheckLegacySigOpsLimit enforces the limit BIP54 places on the number of
// legacy signature operations that can potentially be executed when validating
// the inputs of a transaction. Coinbase transactions are exempt from the limit.
//
// Unlike the limit on the signature operations of a whole block, which counts
// the operations in the scripts a block contains, this limit counts the
// operations in the scripts that are executed to validate a transaction. For
// each input these are the signature script, the public key script of the
// output it spends and, if that is a pay-to-script-hash output, the redeem
// script. Signature operations in witness scripts and tapscripts are not
// counted.
//
// All three kinds of scripts are counted in the same way that BIP16 introduced
// for redeem scripts:
//   - OP_CHECKSIG and OP_CHECKSIGVERIFY count as one signature operation.
//   - OP_CHECKMULTISIG and OP_CHECKMULTISIGVERIFY count as 1 to 16 signature
//     operations if they are immediately preceded by OP_1 to OP_16, and as 20
//     signature operations otherwise.
//
// It makes no difference whether an operation is actually executed or not.
//
// The utxo view must contain an unspent entry for every output that is spent by
// the transaction.
//
// NOTE: The caller is responsible for only calling this function if the
// consensus cleanup soft-fork is active for the block the transaction is in.
func CheckLegacySigOpsLimit(tx *btcutil.Tx, utxoView *UtxoViewpoint) error {
	// Coinbase transactions don't spend any outputs and the size of their
	// signature script is limited.
	if IsCoinBase(tx) {
		return nil
	}

	totalSigOps := 0
	for txInIndex, txIn := range tx.MsgTx().TxIn {
		// Ensure the referenced input transaction is available.
		utxo := utxoView.LookupEntry(txIn.PreviousOutPoint)
		if utxo == nil || utxo.IsSpent() {
			str := fmt.Sprintf("output %v referenced from "+
				"transaction %s:%d either does not exist or "+
				"has already been spent", txIn.PreviousOutPoint,
				tx.Hash(), txInIndex)
			return ruleError(ErrMissingTxOut, str)
		}

		// Count the signature operations in the signature script
		// itself. GetPreciseSigOpCount returns the precise number of
		// signature operations of the script that is passed as its
		// second argument, as long as that isn't a pay-to-script-hash
		// script. A script of that form doesn't contain any signature
		// operations, for which the result of zero for an empty first
		// argument is correct as well.
		sigScript := txIn.SignatureScript
		totalSigOps += txscript.GetPreciseSigOpCount(
			nil, sigScript, true,
		)

		// Count the signature operations in the public key script of
		// the spent output or, if that is a pay-to-script-hash script,
		// in the redeem script that is provided by the signature
		// script.
		totalSigOps += txscript.GetPreciseSigOpCount(
			sigScript, utxo.PkScript(), true,
		)

		// The limit is checked for every input, which avoids counting
		// the operations of the remaining inputs unnecessarily and also
		// makes an overflow of the accumulator impossible.
		if totalSigOps > MaxTxLegacySigOps {
			str := fmt.Sprintf("transaction %v contains too many "+
				"legacy signature operations - got at least "+
				"%d, max %d", tx.Hash(), totalSigOps,
				MaxTxLegacySigOps)
			return ruleError(ErrTooManyLegacySigOps, str)
		}
	}

	return nil
}
