// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

var signetHeader = [4]byte{0xec, 0xc7, 0xda, 0xa2}

// verifyStoredSignetBlocks checks BIP325 solutions in retained active-chain
// blocks before startup trusts chain state written by an older version. Other
// historical consensus rules are not revalidated here.
func (b *BlockChain) verifyStoredSignetBlocks(interrupt <-chan struct{}) error {
	if b.chainParams.SignetChallenge == nil {
		return nil
	}

	var skipped, firstSkipped int32
	var sawRetainedBlock bool
	err := b.db.View(func(dbTx database.Tx) error {
		pruned, err := dbTx.BeenPruned()
		if err != nil {
			return err
		}
		if !pruned {
			genesisPresent, err := dbTx.HasBlock(
				b.chainParams.GenesisHash)
			if err != nil {
				return err
			}
			pruned = !genesisPresent
		}
		for height := int32(1); height <= b.bestChain.Tip().height; height++ {
			if interruptRequested(interrupt) {
				return errInterruptRequested
			}
			node := b.bestChain.NodeByHeight(height)
			haveBlock, err := dbTx.HasBlock(&node.hash)
			if err != nil {
				return err
			}
			if !haveBlock && pruned {
				// Pruning leaves gaps if a Handoff has stored the
				// blocks in another order.
				if sawRetainedBlock &&
					dbHasSpendJournalEntry(dbTx, &node.hash) {

					return fmt.Errorf("missing retained signet block %s "+
						"at height %d", node.hash, height)
				}
				if skipped == 0 {
					firstSkipped = height
				}
				skipped++
				continue
			}
			sawRetainedBlock = true
			block, err := dbFetchBlockByNode(dbTx, node)
			if err != nil {
				return fmt.Errorf("stored signet block %s: %w",
					node.hash, err)
			}
			if err := checkSignetBlockSolution(block,
				b.chainParams.SignetChallenge); err != nil {
				return fmt.Errorf("stored signet block %s at height %d: %w",
					node.hash, block.Height(), err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if skipped > 0 {
		log.Warnf("Skipped BIP325 startup validation for %d pruned "+
			"active-chain blocks, starting at height %d; historical "+
			"solutions were not rechecked", skipped, firstSkipped)
	}
	return nil
}

// appendSignetPush appends a canonical push without interpreting one-byte
// values as small integers.
func appendSignetPush(script, data []byte) []byte {
	switch {
	case len(data) < txscript.OP_PUSHDATA1:
		script = append(script, byte(len(data)))
	case len(data) <= 0xff:
		script = append(script, txscript.OP_PUSHDATA1, byte(len(data)))
	case len(data) <= 0xffff:
		script = append(script, txscript.OP_PUSHDATA2,
			byte(len(data)), byte(len(data)>>8))
	default:
		script = append(script, txscript.OP_PUSHDATA4,
			byte(len(data)), byte(len(data)>>8),
			byte(len(data)>>16), byte(len(data)>>24))
	}
	return append(script, data...)
}

// clearSignetSolution replaces the first nonempty signet solution push with
// a push of only the signet header. It rebuilds parsed pushes in canonical
// form, as the signet block data commits to that exact replacement script.
func clearSignetSolution(script []byte) ([]byte, []byte, bool) {
	tokenizer := txscript.MakeScriptTokenizer(0, script)
	replacement := make([]byte, 0, len(script))
	var solution []byte
	found := false
	for tokenizer.Next() {
		data := tokenizer.Data()
		if len(data) == 0 {
			replacement = append(replacement, tokenizer.Opcode())
			continue
		}
		if !found && len(data) > len(signetHeader) &&
			bytes.Equal(data[:len(signetHeader)], signetHeader[:]) {

			solution = append([]byte(nil), data[len(signetHeader):]...)
			data = signetHeader[:]
			found = true
		}
		replacement = appendSignetPush(replacement, data)
	}
	if !found {
		return script, nil, false
	}
	return replacement, solution, true
}

// parseSignetSolution reads the scriptSig and witness stack serialized after
// the signet header push.
func parseSignetSolution(solution []byte) ([]byte, wire.TxWitness, error) {
	reader := bytes.NewReader(solution)
	sigScript, err := wire.ReadVarBytes(reader, 0, uint32(len(solution)),
		"signet scriptSig")
	if err != nil {
		return nil, nil, err
	}
	count, err := wire.ReadVarInt(reader, 0)
	if err != nil {
		return nil, nil, err
	}
	if count > uint64(reader.Len()) {
		return nil, nil, fmt.Errorf("signet witness count exceeds solution size")
	}
	witness := make(wire.TxWitness, 0, count)
	for range count {
		item, err := wire.ReadVarBytes(reader, 0, uint32(len(solution)),
			"signet witness item")
		if err != nil {
			return nil, nil, err
		}
		witness = append(witness, item)
	}
	if reader.Len() != 0 {
		return nil, nil, fmt.Errorf("trailing signet solution data")
	}
	return sigScript, witness, nil
}

// checkSignetBlockSolution verifies that the solution in the coinbase witness
// commitment spends the virtual output locked by the configured challenge.
// The caller only invokes this for non-genesis blocks.
func checkSignetBlockSolution(block *btcutil.Block, challenge []byte) error {
	if len(block.MsgBlock().Transactions) == 0 {
		return ruleError(ErrNoTransactions, "signet block has no transactions")
	}
	coinbase := block.MsgBlock().Transactions[0]
	modifiedCoinbase := coinbase.Copy()
	commitmentIndex := -1
	for i, txOut := range modifiedCoinbase.TxOut {
		if len(txOut.PkScript) >= CoinbaseWitnessPkScriptLength &&
			bytes.HasPrefix(txOut.PkScript, WitnessMagicBytes) {

			commitmentIndex = i
		}
	}
	if commitmentIndex < 0 {
		return ruleError(ErrInvalidWitnessCommitment,
			"signet block has no witness commitment")
	}

	commitment := modifiedCoinbase.TxOut[commitmentIndex]
	cleared, solution, found := clearSignetSolution(commitment.PkScript)
	if found {
		commitment.PkScript = cleared
	}
	var sigScript []byte
	var witness wire.TxWitness
	if found {
		var err error
		sigScript, witness, err = parseSignetSolution(solution)
		if err != nil {
			return ruleError(ErrScriptValidation,
				fmt.Sprintf("invalid signet solution encoding: %v", err))
		}
	}

	transactions := append([]*btcutil.Tx(nil), block.Transactions()...)
	transactions[0] = btcutil.NewTx(modifiedCoinbase)
	merkleRoot := CalcMerkleRoot(transactions, false)
	header := &block.MsgBlock().Header
	var blockData [72]byte
	binary.LittleEndian.PutUint32(blockData[:4], uint32(header.Version))
	copy(blockData[4:36], header.PrevBlock[:])
	copy(blockData[36:68], merkleRoot[:])
	binary.LittleEndian.PutUint32(blockData[68:], uint32(header.Timestamp.Unix()))

	toSpend := wire.NewMsgTx(0)
	toSpend.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{},
			Index: wire.MaxPrevOutIndex},
		SignatureScript: appendSignetPush([]byte{txscript.OP_0},
			blockData[:]),
		Sequence: 0,
	})
	toSpend.AddTxOut(&wire.TxOut{PkScript: challenge})

	toSign := wire.NewMsgTx(0)
	toSign.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: toSpend.TxHash(), Index: 0},
		SignatureScript:  sigScript,
		Witness:          witness,
		Sequence:         0,
	})
	toSign.AddTxOut(&wire.TxOut{PkScript: []byte{txscript.OP_RETURN}})

	flags := txscript.ScriptBip16 | txscript.ScriptVerifyWitness |
		txscript.ScriptVerifyDERSignatures | txscript.ScriptStrictMultiSig
	fetcher := txscript.NewCannedPrevOutputFetcher(challenge, 0)
	hashes := txscript.NewTxSigHashes(toSign, fetcher)
	engine, err := txscript.NewEngine(challenge, toSign, 0, flags,
		nil, hashes, 0, fetcher)
	if err == nil {
		err = engine.Execute()
	}
	if err != nil {
		return ruleError(ErrScriptValidation,
			fmt.Sprintf("invalid signet block solution: %v", err))
	}
	return nil
}
