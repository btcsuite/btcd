package blockchain

import (
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
)

// BlockContext holds everything outside of a block that decides whether the
// block is valid at its place in the header chain, apart from the coins it
// spends. It is a snapshot: its checks take no lock and read no chain state, so
// any number of blocks can be checked at once and in any order.
type BlockContext struct {
	// node is the header of the block. Only the fields of the node and of
	// its ancestors that never change after creation may be read.
	node *blockNode

	params      *chaincfg.Params
	scriptFlags txscript.ScriptFlags

	// runScripts is false when a checkpoint vouches for the block.
	runScripts bool

	// scripts says where the scripts of the block run.
	scripts scriptMode

	sigCache  *txscript.SigCache
	hashCache *txscript.HashCache
}

// blockContext returns the context for the checks of node's block.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) blockContext(node *blockNode) (*BlockContext, error) {
	scriptFlags, err := b.blockScriptFlags(node)
	if err != nil {
		return nil, err
	}

	return &BlockContext{
		node:        node,
		params:      b.chainParams,
		scriptFlags: scriptFlags,

		// Skip scripts only when the best header chain proves this
		// block is an ancestor of a configured checkpoint. A
		// checkpoint at a higher height does not validate an
		// off-checkpoint branch that has not reached it.
		runScripts: !b.canFastAdd(&node.hash),
		sigCache:   b.sigCache,
		hashCache:  b.hashCache,
	}, nil
}

// BlockContext returns the context for the checks of the block at the given
// height of the best header chain. The block itself doesn't have to be known.
// The caller is expected to check several blocks at once, so the returned
// context runs scripts on the goroutine that calls CheckConnect and doesn't use
// the shared signature caches.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockContext(height int32) (*BlockContext, error) {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	node := b.bestHeader.NodeByHeight(height)
	if node == nil || node.parent == nil {
		return nil, fmt.Errorf("no block context for height %d", height)
	}
	ctx, err := b.blockContext(node)
	if err != nil {
		return nil, err
	}
	ctx.scripts.serial = true
	ctx.sigCache, ctx.hashCache = nil, nil

	return ctx, nil
}

// ShareScripts lets other goroutines help CheckConnect with the scripts of a
// large block. CheckConnect calls offer, over and over and from all goroutines
// that take part, with a function that does a share of the work until none is
// left. Offer must not block. It returns whether another goroutine is going to
// call the function, which must then happen, exactly once. CheckConnect returns
// after all of these calls have.
//
// The outcome doesn't depend on who helps. The context must come from
// BlockChain.BlockContext.
func (c *BlockContext) ShareScripts(offer func(work func()) bool) {
	c.scripts.offer = offer
}

// OverwrittenCoinBases returns the heights of the blocks whose coinbase outputs
// don't exist at the given height of the best header chain, because a later
// block has overwritten them before they were spent.
//
// This has happened twice on mainnet, and BIP0030 forbids it since. The hash of
// the later block decides, because it commits to everything up to there, so no
// other chain is affected. A tip between the two blocks still has the outputs of
// the first.
//
// This function is safe for concurrent access.
func (b *BlockChain) OverwrittenCoinBases(tip int32) []int32 {
	var heights []int32
	for _, pair := range [...]struct{ first, again int32 }{
		{91722, 91880}, {91812, 91842},
	} {
		if pair.again > tip {
			continue
		}
		node := b.bestHeader.NodeByHeight(pair.again)
		if node != nil && isBIP0030Node(node) {
			heights = append(heights, pair.first)
		}
	}

	return heights
}

// CheckpointedTo returns the height up to which a BlockContext has no scripts to
// run, because the best header chain reaches a checkpoint there. It is zero if
// there is none.
//
// This function is safe for concurrent access.
func (b *BlockChain) CheckpointedTo() int32 {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	for i := len(b.checkpoints) - 1; i >= 0; i-- {
		if b.canFastAdd(b.checkpoints[i].Hash) {
			return b.checkpoints[i].Height
		}
	}

	return 0
}

// Height returns the height of the block.
func (c *BlockContext) Height() int32 { return c.node.height }

// Hash returns the hash of the block.
func (c *BlockContext) Hash() chainhash.Hash { return c.node.hash }

// SkipScripts makes CheckConnect trust the scripts of the block. This is for
// callers that know the block to be an ancestor of one that they trust.
func (c *BlockContext) SkipScripts() { c.runScripts = false }

// CheckBlock performs every check on the block that doesn't need the coins it
// spends. The header must have been accepted already, which is implied by the
// existence of the context.
//
// This function is safe for concurrent access.
func (c *BlockContext) CheckBlock(block *btcutil.Block,
	timeSource MedianTimeSource) error {

	if *block.Hash() != c.node.hash {
		return AssertError(fmt.Sprintf("block %v checked in the "+
			"context of %v", block.Hash(), c.node.hash))
	}
	err := checkBlockSanity(block, c.params.PowLimit, timeSource, BFNone)
	if err != nil {
		return err
	}

	csvActive := c.scriptFlags&txscript.ScriptVerifyCheckSequenceVerify != 0
	segwitActive := c.scriptFlags&txscript.ScriptVerifyWitness != 0

	return checkBlockBody(block, c.node.parent, c.params, false, csvActive,
		segwitActive)
}

// CheckConnect performs the checks that need the coins spent by the block. The
// view must hold every coin that the block spends and that an earlier block
// created. The caller vouches that these coins are unspent at the block, and
// that no output of the block overwrites an unspent one (BIP0030). The view is
// updated as if the block was connected. If spent is not nil, the outputs that
// the block spends are appended to it, in the order of the inputs.
//
// This function is safe for concurrent access, given separate views.
func (c *BlockContext) CheckConnect(block *btcutil.Block,
	view *UtxoViewpoint, spent *[]SpentTxOut) error {

	if *block.Hash() != c.node.hash {
		return AssertError(fmt.Sprintf("block %v connected in the "+
			"context of %v", block.Hash(), c.node.hash))
	}

	return c.connect(block, view, spent)
}

// connect checks the block against the coins in the view and updates the view
// as if the block was connected.
func (c *BlockContext) connect(block *btcutil.Block, view *UtxoViewpoint,
	stxos *[]SpentTxOut) error {

	node, scriptFlags := c.node, c.scriptFlags
	enforceBIP0016 := scriptFlags&txscript.ScriptBip16 != 0
	enforceSegWit := scriptFlags&txscript.ScriptVerifyWitness != 0

	// Count signature operations and check inputs in block order. This makes
	// outputs available only after their creating transaction is checked.
	// The preliminary block sanity checks count signature operations without
	// the input scripts; the check here includes pay-to-script-hash inputs.
	transactions := block.Transactions()
	totalSigOpCost := 0
	var totalFees int64
	for i, tx := range transactions {
		// Since the first (and only the first) transaction has
		// already been verified to be a coinbase transaction,
		// use i == 0 as an optimization for the flag to
		// countP2SHSigOps for whether or not the transaction is
		// a coinbase transaction rather than having to do a
		// full coinbase check again.
		sigOpCost, err := GetSigOpCost(tx, i == 0, view, enforceBIP0016,
			enforceSegWit)
		if err != nil {
			return err
		}

		// Check for overflow or going over the limits.  We have to do
		// this on every loop iteration to avoid overflow.
		lastSigOpCost := totalSigOpCost
		totalSigOpCost += sigOpCost
		if totalSigOpCost < lastSigOpCost || totalSigOpCost > MaxBlockSigOpsCost {
			str := fmt.Sprintf("block contains too many "+
				"signature operations - got %v, max %v",
				totalSigOpCost, MaxBlockSigOpsCost)
			return ruleError(ErrTooManySigOps, str)
		}

		// Check the transaction inputs and accumulate the total fees.
		txFee, err := CheckTransactionInputs(tx, node.height, view,
			c.params)
		if err != nil {
			return err
		}

		// Sum the total fees and ensure we don't overflow the
		// accumulator.
		lastTotalFees := totalFees
		totalFees += txFee
		if totalFees < lastTotalFees {
			return ruleError(ErrBadFees, "total fees for block "+
				"overflows accumulator")
		}

		// Add all of the outputs for this transaction which are not
		// provably unspendable as available utxos.  Also, the passed
		// spent txos slice is updated to contain an entry for each
		// spent txout in the order each transaction spends them.
		err = view.connectTransaction(tx, node.height, stxos)
		if err != nil {
			return err
		}
	}

	// The total output values of the coinbase transaction must not exceed
	// the expected subsidy value plus total transaction fees gained from
	// mining the block.  It is safe to ignore overflow and out of range
	// errors here because those error conditions would have already been
	// caught by checkTransactionSanity.
	var totalSatoshiOut int64
	for _, txOut := range transactions[0].MsgTx().TxOut {
		totalSatoshiOut += txOut.Value
	}
	expectedSatoshiOut := CalcBlockSubsidy(node.height, c.params) +
		totalFees
	if totalSatoshiOut > expectedSatoshiOut {
		str := fmt.Sprintf("coinbase transaction for block pays %v "+
			"which is more than expected value of %v",
			totalSatoshiOut, expectedSatoshiOut)
		return ruleError(ErrBadCoinbaseValue, str)
	}

	// Enforce sequence locks once CSV is active.
	if scriptFlags&txscript.ScriptVerifyCheckSequenceVerify != 0 {
		// We obtain the MTP of the *previous* block in order to
		// determine if transactions in the current block are final.
		medianTime := CalcPastMedianTime(node.parent)

		// Additionally, if the CSV soft-fork package is now active,
		// then we also enforce the relative sequence number based
		// lock-times within the inputs of all transactions in this
		// candidate block.
		for _, tx := range block.Transactions() {
			// A transaction can only be included within a block
			// once the sequence locks of *all* its inputs are
			// active.
			sequenceLock, err := sequenceLockAt(node, tx, view, true)
			if err != nil {
				return err
			}
			if !SequenceLockActive(sequenceLock, node.height,
				medianTime) {
				str := fmt.Sprintf("block contains " +
					"transaction whose input sequence " +
					"locks are not met")
				return ruleError(ErrUnfinalizedTx, str)
			}
		}
	}

	// Now that the inexpensive checks are done and have passed, verify the
	// transactions are actually allowed to spend the coins by running the
	// expensive ECDSA signature check scripts.  Doing this last helps
	// prevent CPU exhaustion attacks.
	if c.runScripts {
		err := checkBlockScripts(block, view, scriptFlags, c.sigCache,
			c.hashCache, c.scripts)
		if err != nil {
			return err
		}
	}

	// Update the best hash for view to include this block since all of its
	// transactions have been connected.
	view.SetBestHash(&node.hash)

	return nil
}
