// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal"
	"github.com/btcsuite/btcd/wire/v2"
)

// verifyUnreachedCheckpointScripts checks best-chain blocks that older btcd
// versions could have connected without checking scripts. The window after the
// last reached checkpoint is the only one that can still contain such a block:
// reaching the next checkpoint would have fixed that chain's ancestry.
func (b *BlockChain) verifyUnreachedCheckpointScripts(
	interrupt <-chan struct{}) error {

	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	checkpoint, err := b.findPreviousCheckpoint()
	if err != nil || b.nextCheckpoint == nil {
		return err
	}

	tip := b.bestChain.Tip()
	firstHeight := int32(1)
	if checkpoint != nil {
		firstHeight = checkpoint.height + 1
	}
	var pruned, sawRetainedBlock bool
	err = b.db.View(func(tx database.Tx) error {
		var err error
		pruned, err = tx.BeenPruned()
		if err != nil {
			return err
		}
		if !pruned {
			var genesisPresent bool
			genesisPresent, err = tx.HasBlock(b.chainParams.GenesisHash)
			if err != nil {
				return err
			}
			pruned = !genesisPresent
		}
		if checkpoint != nil {
			sawRetainedBlock, err = tx.HasBlock(&checkpoint.hash)
		}
		return err
	})
	if err != nil {
		return err
	}
	var skipped, firstSkipped, partial int32
	for height := firstHeight; height <= tip.height; height++ {
		if interruptRequested(interrupt) {
			return internal.ErrInterruptRequested
		}

		node := b.bestChain.NodeByHeight(height)
		var block *btcutil.Block
		var stxos []SpentTxOut
		var missing bool
		err := b.db.View(func(tx database.Tx) error {
			haveBlock, err := tx.HasBlock(&node.hash)
			if err != nil {
				return err
			}
			if !haveBlock && pruned {
				missing = true
				return nil
			}
			block, err = dbFetchBlockByNode(tx, node)
			if err != nil {
				return err
			}
			stxos, err = dbFetchSpendJournalEntry(tx, block)
			return err
		})
		if err != nil {
			return fmt.Errorf("cannot verify stored block %s at height %d "+
				"below unreached checkpoint %d: %w; resync from genesis",
				node.hash, height, b.nextCheckpoint.Height, err)
		}
		if missing {
			if sawRetainedBlock {
				return fmt.Errorf("missing retained block %s at height %d "+
					"below unreached checkpoint %d; resync from genesis",
					node.hash, height, b.nextCheckpoint.Height)
			}
			if skipped == 0 {
				firstSkipped = height
			}
			skipped++
			continue
		}
		sawRetainedBlock = true
		if err := checkBlockSanity(block, b.chainParams.PowLimit,
			b.timeSource, BFNone); err != nil {

			return fmt.Errorf("stored block %s at height %d fails sanity "+
				"below unreached checkpoint %d: %w; resync from "+
				"genesis", node.hash, height, b.nextCheckpoint.Height, err)
		}
		if err := b.checkBlockContext(block, node.parent, BFNone); err != nil {
			return fmt.Errorf("stored block %s at height %d fails context "+
				"below unreached checkpoint %d: %w; resync from "+
				"genesis", node.hash, height, b.nextCheckpoint.Height, err)
		}

		view := NewUtxoViewpoint()
		fullCheck := !bip0030CheckNeeded(node, b.chainParams)
		var externalInputs map[wire.OutPoint]struct{}
		if fullCheck {
			externalInputs = make(map[wire.OutPoint]struct{})
			for _, outpoint := range view.findInputsToFetch(block) {
				externalInputs[outpoint] = struct{}{}
			}
		}
		stxoIndex := 0
		for _, tx := range block.Transactions()[1:] {
			for _, txIn := range tx.MsgTx().TxIn {
				stxo := &stxos[stxoIndex]
				stxoIndex++
				if fullCheck {
					if _, ok := externalInputs[txIn.PreviousOutPoint]; !ok {
						continue
					}
				}
				view.entries[txIn.PreviousOutPoint] = &UtxoEntry{
					amount:      stxo.Amount,
					pkScript:    stxo.PkScript,
					blockHeight: stxo.Height,
				}
				if stxo.IsCoinBase {
					view.entries[txIn.PreviousOutPoint].packedFlags |= tfCoinBase
				}
			}
		}
		if fullCheck {
			for _, stxo := range stxos {
				if stxo.Height == 0 {
					return fmt.Errorf("cannot verify stored block %s at "+
						"height %d below unreached checkpoint %d: "+
						"spend journal lacks origin height; resync "+
						"from genesis", node.hash, height,
						b.nextCheckpoint.Height)
				}
			}
			view.SetBestHash(&node.parent.hash)
			if err := b.checkConnectBlock(node, block, view, nil); err != nil {
				return fmt.Errorf("stored block %s at height %d fails "+
					"connection below unreached checkpoint %d: %w; "+
					"resync from genesis", node.hash, height,
					b.nextCheckpoint.Height, err)
			}
			continue
		}

		flags, err := b.blockScriptFlags(node)
		if err != nil {
			return err
		}
		if err := checkBlockScripts(block, view, flags, nil, nil); err != nil {
			return fmt.Errorf("stored block %s at height %d fails script "+
				"validation below unreached checkpoint %d: %w; "+
				"resync from genesis", node.hash, height,
				b.nextCheckpoint.Height, err)
		}
		partial++
	}
	if skipped > 0 {
		log.Warnf("Skipped startup validation for %d pruned active-chain "+
			"blocks below unreached checkpoint %d, starting at height %d; "+
			"historical chain state was not fully rechecked", skipped,
			b.nextCheckpoint.Height, firstSkipped)
	}
	if partial > 0 {
		log.Warnf("Startup rechecked scripts and context for %d active-chain "+
			"blocks below unreached checkpoint %d, but could not fully "+
			"verify their historical BIP30 and input state", partial,
			b.nextCheckpoint.Height)
	}

	return nil
}
