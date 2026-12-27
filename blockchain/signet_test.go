// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func signetTestBlock(prevHash chainhash.Hash, timestamp time.Time,
	solution []byte) *btcutil.Block {

	coinbase := wire.NewMsgTx(1)
	coinbase.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex},
		SignatureScript:  []byte{txscript.OP_1, txscript.OP_1},
		Witness:          wire.TxWitness{make([]byte, CoinbaseWitnessDataLen)},
	})
	coinbase.AddTxOut(&wire.TxOut{PkScript: []byte{txscript.OP_TRUE}})
	var preimage [2 * chainhash.HashSize]byte
	commitment := chainhash.DoubleHashB(preimage[:])
	commitmentScript := append(append([]byte(nil), WitnessMagicBytes...),
		commitment...)
	if solution != nil {
		commitmentScript = appendSignetPush(commitmentScript,
			append(signetHeader[:], solution...))
	}
	coinbase.AddTxOut(&wire.TxOut{PkScript: commitmentScript})
	return btcutil.NewBlock(&wire.MsgBlock{
		Header: wire.BlockHeader{
			Version:    4,
			PrevBlock:  prevHash,
			MerkleRoot: coinbase.TxHash(),
			Timestamp:  timestamp,
			Bits:       chaincfg.SigNetParams.PowLimitBits,
		},
		Transactions: []*wire.MsgTx{coinbase},
	})
}

// TestSignetBlockSolution checks the block context path with both empty and
// malformed solutions, including the checkpoint fast-add mode.
func TestSignetBlockSolution(t *testing.T) {
	params := chaincfg.CustomSignetParams([]byte{txscript.OP_TRUE}, nil)
	chain := newFakeChain(&params)
	tip := chain.bestChain.Tip()
	block := signetTestBlock(tip.hash,
		time.Unix(tip.timestamp, 0).Add(10*time.Minute), nil)
	require.NoError(t, ValidateWitnessCommitment(block))
	require.NoError(t, chain.checkBlockContext(block, tip, BFNone))
	require.NoError(t, chain.checkBlockContext(block, tip, BFFastAdd))

	// The signature script and witness stack can both be empty when the
	// challenge itself succeeds without them.
	emptySolution := signetTestBlock(tip.hash,
		time.Unix(tip.timestamp, 0).Add(10*time.Minute), []byte{0, 0})
	require.NoError(t, chain.checkBlockContext(emptySolution, tip, BFNone))

	for _, challenge := range [][]byte{
		{txscript.OP_FALSE}, chaincfg.DefaultSignetChallenge,
	} {
		params := chaincfg.CustomSignetParams(challenge, nil)
		chain := newFakeChain(&params)
		tip := chain.bestChain.Tip()
		block := signetTestBlock(tip.hash,
			time.Unix(tip.timestamp, 0).Add(10*time.Minute), nil)
		err := chain.checkBlockContext(block, tip, BFNone)
		var ruleErr RuleError
		require.ErrorAs(t, err, &ruleErr)
		require.Equal(t, ErrScriptValidation, ruleErr.ErrorCode)
	}

	malformed := signetTestBlock(tip.hash,
		time.Unix(tip.timestamp, 0).Add(10*time.Minute), []byte{0xfd})
	err := chain.checkBlockContext(malformed, tip, BFNone)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrScriptValidation, ruleErr.ErrorCode)
}

// TestSignetSignatureBindsBlockData checks a signed custom challenge and
// verifies that changing the signed timestamp invalidates its solution.
func TestSignetSignatureBindsBlockData(t *testing.T) {
	key, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{1}, 32))
	challenge := appendSignetPush(nil, key.PubKey().SerializeCompressed())
	challenge = append(challenge, txscript.OP_CHECKSIG)
	params := chaincfg.CustomSignetParams(challenge, nil)
	chain := newFakeChain(&params)
	tip := chain.bestChain.Tip()
	timestamp := time.Unix(tip.timestamp, 0).Add(10 * time.Minute)

	// The header-only push is the coinbase script committed to by the
	// virtual transaction, before the signature is inserted.
	unsigned := signetTestBlock(tip.hash, timestamp, []byte{})
	var blockData [72]byte
	binary.LittleEndian.PutUint32(blockData[:4],
		uint32(unsigned.MsgBlock().Header.Version))
	copy(blockData[4:36], tip.hash[:])
	copy(blockData[36:68], unsigned.MsgBlock().Header.MerkleRoot[:])
	binary.LittleEndian.PutUint32(blockData[68:], uint32(timestamp.Unix()))
	toSpend := wire.NewMsgTx(0)
	toSpend.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex},
		SignatureScript: appendSignetPush([]byte{txscript.OP_0},
			blockData[:]),
	})
	toSpend.AddTxOut(&wire.TxOut{PkScript: challenge})
	toSign := wire.NewMsgTx(0)
	toSign.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: toSpend.TxHash(), Index: 0},
	})
	toSign.AddTxOut(&wire.TxOut{PkScript: []byte{txscript.OP_RETURN}})
	signature, err := txscript.RawTxInSignature(toSign, 0, challenge,
		txscript.SigHashAll, key)
	require.NoError(t, err)
	sigScript := appendSignetPush(nil, signature)
	var solution bytes.Buffer
	require.NoError(t, wire.WriteVarBytes(&solution, 0, sigScript))
	require.NoError(t, wire.WriteVarInt(&solution, 0, 0))

	block := signetTestBlock(tip.hash, timestamp, solution.Bytes())
	require.NoError(t, ValidateWitnessCommitment(block))
	require.NoError(t, chain.checkBlockContext(block, tip, BFNone))
	require.NoError(t, chain.checkBlockContext(block, tip, BFFastAdd))

	block.MsgBlock().Header.Timestamp = timestamp.Add(time.Minute)
	err = chain.checkBlockContext(block, tip, BFNone)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrScriptValidation, ruleErr.ErrorCode)
}

// TestStoredSignetBlockUpgrade rejects a block persisted before signet
// solution checks were enforced, even when the old index marks it valid.
func TestStoredSignetBlockUpgrade(t *testing.T) {
	params := chaincfg.CustomSignetParams([]byte{txscript.OP_FALSE}, nil)
	path := filepath.Join(t.TempDir(), "blocks")
	db, err := database.Create("ffldb", path, params.Net)
	require.NoError(t, err)
	oldParams := params
	oldParams.SignetChallenge = nil
	oldChain, err := New(&Config{
		DB: db, ChainParams: &oldParams, TimeSource: NewMedianTime(),
	})
	require.NoError(t, err)
	tip := oldChain.bestChain.Tip()
	block := signetTestBlock(tip.hash,
		time.Unix(tip.timestamp, 0).Add(10*time.Minute), nil)
	_, _, err = oldChain.ProcessBlock(block, BFNoPoWCheck)
	require.NoError(t, err)
	require.Equal(t, *block.Hash(), oldChain.BestSnapshot().Hash)
	require.NoError(t, db.Close())

	db, err = database.Open("ffldb", path, params.Net)
	require.NoError(t, err)
	defer db.Close()
	_, err = New(&Config{
		DB: db, ChainParams: &params, TimeSource: NewMedianTime(),
	})
	require.ErrorContains(t, err, "stored signet block")
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrScriptValidation, ruleErr.ErrorCode)
}

// TestStoredSignetSideBranch checks a legacy side block when a new block
// would attach it, while leaving the valid active chain usable at startup.
func TestStoredSignetSideBranch(t *testing.T) {
	params := chaincfg.CustomSignetParams([]byte{txscript.OP_TRUE}, nil)
	path := filepath.Join(t.TempDir(), "blocks")
	db, err := database.Create("ffldb", path, params.Net)
	require.NoError(t, err)
	oldParams := params
	oldParams.SignetChallenge = nil
	oldChain, err := New(&Config{
		DB: db, ChainParams: &oldParams, TimeSource: NewMedianTime(),
	})
	require.NoError(t, err)
	tip := oldChain.bestChain.Tip()
	active := signetTestBlock(tip.hash,
		time.Unix(tip.timestamp, 0).Add(10*time.Minute), nil)
	isMain, isOrphan, err := oldChain.ProcessBlock(active, BFNoPoWCheck)
	require.NoError(t, err)
	require.True(t, isMain)
	require.False(t, isOrphan)
	side := signetTestBlock(tip.hash,
		time.Unix(tip.timestamp, 0).Add(11*time.Minute), []byte{0xfd})
	isMain, isOrphan, err = oldChain.ProcessBlock(side, BFNoPoWCheck)
	require.NoError(t, err)
	require.False(t, isMain)
	require.False(t, isOrphan)
	sideNode := oldChain.index.LookupNode(side.Hash())
	oldChain.index.SetStatusFlags(sideNode, statusValid)
	require.NoError(t, oldChain.index.flushToDB())
	require.NoError(t, db.Close())

	db, err = database.Open("ffldb", path, params.Net)
	require.NoError(t, err)
	defer db.Close()
	chain, err := New(&Config{
		DB: db, ChainParams: &params, TimeSource: NewMedianTime(),
	})
	require.NoError(t, err)
	require.Equal(t, *active.Hash(), chain.BestSnapshot().Hash)

	child := signetTestBlock(*side.Hash(),
		time.Unix(tip.timestamp, 0).Add(20*time.Minute), nil)
	child.MsgBlock().Transactions[0].TxIn[0].SignatureScript = []byte{
		txscript.OP_2, txscript.OP_1,
	}
	child.MsgBlock().Header.MerkleRoot =
		child.MsgBlock().Transactions[0].TxHash()
	_, _, err = chain.ProcessBlock(child, BFNoPoWCheck)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrScriptValidation, ruleErr.ErrorCode)
	require.Equal(t, *active.Hash(), chain.BestSnapshot().Hash)
	require.True(t, chain.index.NodeStatus(
		chain.index.LookupNode(side.Hash())).KnownInvalid())
	require.False(t, chain.index.NodeStatus(
		chain.index.LookupNode(side.Hash())).KnownValid())
}

type prunedSignetDB struct {
	database.DB
	missing    chainhash.Hash
	genesis    chainhash.Hash
	singleFile bool
}

func (d *prunedSignetDB) View(fn func(database.Tx) error) error {
	return d.DB.View(func(tx database.Tx) error {
		return fn(&prunedSignetTx{Tx: tx, missing: d.missing,
			genesis: d.genesis, singleFile: d.singleFile})
	})
}

type prunedSignetTx struct {
	database.Tx
	missing    chainhash.Hash
	genesis    chainhash.Hash
	singleFile bool
}

func (tx *prunedSignetTx) BeenPruned() (bool, error) {
	return !tx.singleFile, nil
}

func (tx *prunedSignetTx) HasBlock(hash *chainhash.Hash) (bool, error) {
	if *hash == tx.missing || tx.singleFile && *hash == tx.genesis {
		return false, nil
	}
	return tx.Tx.HasBlock(hash)
}

func (tx *prunedSignetTx) FetchBlock(hash *chainhash.Hash) ([]byte, error) {
	if *hash == tx.missing || tx.singleFile && *hash == tx.genesis {
		return nil, errors.New("block was pruned")
	}
	return tx.Tx.FetchBlock(hash)
}

// TestStoredSignetPrunedHistory keeps the available tip after an earlier
// active-chain block body has been pruned and cannot be rechecked.
func TestStoredSignetPrunedHistory(t *testing.T) {
	params := chaincfg.CustomSignetParams([]byte{txscript.OP_TRUE}, nil)
	path := filepath.Join(t.TempDir(), "blocks")
	db, err := database.Create("ffldb", path, params.Net)
	require.NoError(t, err)
	oldParams := params
	oldParams.SignetChallenge = nil
	oldChain, err := New(&Config{
		DB: db, ChainParams: &oldParams, TimeSource: NewMedianTime(),
	})
	require.NoError(t, err)
	tip := oldChain.bestChain.Tip()
	first := signetTestBlock(tip.hash,
		time.Unix(tip.timestamp, 0).Add(10*time.Minute), nil)
	_, _, err = oldChain.ProcessBlock(first, BFNoPoWCheck)
	require.NoError(t, err)
	second := signetTestBlock(*first.Hash(),
		time.Unix(tip.timestamp, 0).Add(20*time.Minute), nil)
	second.MsgBlock().Transactions[0].TxIn[0].SignatureScript = []byte{
		txscript.OP_2, txscript.OP_1,
	}
	second.MsgBlock().Header.MerkleRoot =
		second.MsgBlock().Transactions[0].TxHash()
	_, _, err = oldChain.ProcessBlock(second, BFNoPoWCheck)
	require.NoError(t, err)
	third := signetTestBlock(*second.Hash(),
		time.Unix(tip.timestamp, 0).Add(30*time.Minute), nil)
	third.MsgBlock().Transactions[0].TxIn[0].SignatureScript = []byte{
		txscript.OP_3, txscript.OP_1,
	}
	third.MsgBlock().Header.MerkleRoot =
		third.MsgBlock().Transactions[0].TxHash()
	_, _, err = oldChain.ProcessBlock(third, BFNoPoWCheck)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	db, err = database.Open("ffldb", path, params.Net)
	require.NoError(t, err)
	defer db.Close()
	for _, singleFile := range []bool{false, true} {
		chain, err := New(&Config{
			DB: &prunedSignetDB{
				DB: db, missing: *first.Hash(),
				genesis: *params.GenesisHash, singleFile: singleFile,
			},
			ChainParams: &params, TimeSource: NewMedianTime(),
		})
		require.NoError(t, err)
		require.Equal(t, *third.Hash(), chain.BestSnapshot().Hash)
	}
	_, err = New(&Config{
		DB: &prunedSignetDB{
			DB: db, missing: *second.Hash(), genesis: *params.GenesisHash,
		},
		ChainParams: &params, TimeSource: NewMedianTime(),
	})
	require.ErrorContains(t, err, "missing retained signet block")

	// A gap is fine if the spend journal shows that the block was pruned.
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return dbPruneSpendJournalEntry(
			tx, []chainhash.Hash{*second.Hash()})
	}))
	_, err = New(&Config{
		DB: &prunedSignetDB{
			DB: db, missing: *second.Hash(), genesis: *params.GenesisHash,
		},
		ChainParams: &params,
		TimeSource:  NewMedianTime(),
	})
	require.NoError(t, err)
}
