// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/internal"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

type rebuildPreflightDB struct {
	database.DB
	unreadable chainhash.Hash
	pruned     bool
}

func (d *rebuildPreflightDB) View(fn func(database.Tx) error) error {
	return d.DB.View(func(tx database.Tx) error {
		return fn(&rebuildPreflightTx{Tx: tx, unreadable: d.unreadable,
			pruned: d.pruned})
	})
}

type rebuildPreflightTx struct {
	database.Tx
	unreadable chainhash.Hash
	pruned     bool
}

type rebuildInterruptDB struct {
	database.DB
	interrupt chan struct{}
	triggered bool
}

func (d *rebuildInterruptDB) Update(fn func(database.Tx) error) error {
	err := d.DB.Update(fn)
	if err == nil && !d.triggered {
		close(d.interrupt)
		d.triggered = true
	}
	return err
}

func (tx *rebuildPreflightTx) BeenPruned() (bool, error) {
	return tx.pruned, nil
}

func (tx *rebuildPreflightTx) FetchBlock(hash *chainhash.Hash) ([]byte, error) {
	if *hash == tx.unreadable {
		return nil, errors.New("injected unreadable block")
	}
	return tx.Tx.FetchBlock(hash)
}

// TestRebuildUtxoSet removes an already persisted phantom while preserving
// outputs from retained best-chain blocks across a further restart.
func TestRebuildUtxoSet(t *testing.T) {
	params := chaincfg.RegressionNetParams
	path := filepath.Join(t.TempDir(), "blocks")
	db, err := database.Create("ffldb", path, params.Net)
	require.NoError(t, err)
	newChain := func(db database.DB, rebuild bool) *BlockChain {
		chain, err := New(&Config{
			DB: db, ChainParams: &params, TimeSource: NewMedianTime(),
			RebuildUtxoSet: rebuild, UtxoCacheMaxSize: 1 << 20,
		})
		require.NoError(t, err)
		return chain
	}
	chain := newChain(db, false)

	coinbase := wire.NewMsgTx(wire.TxVersion)
	coinbase.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex},
		SignatureScript:  []byte{txscript.OP_1, txscript.OP_1},
	})
	coinbase.AddTxOut(&wire.TxOut{
		Value: 50e8, PkScript: []byte{txscript.OP_TRUE},
	})
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  params.GenesisBlock.Header.Timestamp.Add(10 * time.Minute),
		Bits:       params.PowLimitBits,
	}
	for checkProofOfWork(&header, params.PowLimit, BFNone) != nil {
		header.Nonce++
	}
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header: header, Transactions: []*wire.MsgTx{coinbase},
	})
	_, _, err = chain.ProcessBlock(block, BFNone)
	require.NoError(t, err)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	legitimate := wire.OutPoint{Hash: coinbase.TxHash(), Index: 0}
	phantom := wire.OutPoint{Hash: chainhash.Hash{0x42}, Index: 0}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return dbPutUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName),
			phantom, &UtxoEntry{amount: 1, pkScript: []byte{txscript.OP_TRUE},
				blockHeight: 1})
	}))
	entry, err := chain.FetchUtxoEntry(phantom)
	require.NoError(t, err)
	require.NotNil(t, entry)

	// Failed preflight checks must leave the persisted set intact.
	for _, preflight := range []rebuildPreflightDB{
		{DB: db, unreadable: *block.Hash()},
		{DB: db, pruned: true},
	} {
		chain.db = &preflight
		require.Error(t, chain.maybeRebuildUtxoSet(true, nil))
		chain.db = db
		entry, err := chain.FetchUtxoEntry(phantom)
		require.NoError(t, err)
		require.NotNil(t, entry)
	}
	require.NoError(t, db.Close())

	db, err = database.Open("ffldb", path, params.Net)
	require.NoError(t, err)
	chain = newChain(db, true)
	require.Equal(t, int32(1), chain.BestSnapshot().Height)
	entry, err = chain.FetchUtxoEntry(phantom)
	require.NoError(t, err)
	require.Nil(t, entry)
	entry, err = chain.FetchUtxoEntry(legitimate)
	require.NoError(t, err)
	require.NotNil(t, entry)
	require.Equal(t, int64(50e8), entry.Amount())
	require.NoError(t, db.Close())

	db, err = database.Open("ffldb", path, params.Net)
	require.NoError(t, err)
	chain = newChain(db, false)
	entry, err = chain.FetchUtxoEntry(phantom)
	require.NoError(t, err)
	require.Nil(t, entry)
	entry, err = chain.FetchUtxoEntry(legitimate)
	require.NoError(t, err)
	require.NotNil(t, entry)

	// Interrupt after the atomic reset and before the replay flush. A
	// regular startup must resume from the persisted genesis marker.
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return dbPutUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName),
			phantom, &UtxoEntry{amount: 1, pkScript: []byte{txscript.OP_TRUE},
				blockHeight: 1})
	}))
	interrupt := make(chan struct{})
	chain.db = &rebuildInterruptDB{DB: db, interrupt: interrupt}
	require.ErrorIs(
		t, chain.maybeRebuildUtxoSet(true, interrupt),
		internal.ErrInterruptRequested,
	)
	var status []byte
	require.NoError(t, db.View(func(tx database.Tx) error {
		status = dbFetchUtxoStateConsistency(tx)
		return nil
	}))
	require.Equal(t, params.GenesisHash[:], status)
	require.NoError(t, db.Close())

	db, err = database.Open("ffldb", path, params.Net)
	require.NoError(t, err)
	chain = newChain(db, false)
	entry, err = chain.FetchUtxoEntry(phantom)
	require.NoError(t, err)
	require.Nil(t, entry)
	entry, err = chain.FetchUtxoEntry(legitimate)
	require.NoError(t, err)
	require.NotNil(t, entry)

	// Interrupt after the first batch while old entries remain. A normal
	// restart must finish clearing the bucket before it replays the block.
	require.NoError(t, db.Update(func(tx database.Tx) error {
		bucket := tx.Metadata().Bucket(utxoSetBucketName)
		for i := range utxoClearBatchSize + 1 {
			op := wire.OutPoint{Hash: phantom.Hash, Index: uint32(i)}
			err := dbPutUtxoEntry(bucket, op, &UtxoEntry{
				amount: 1, pkScript: []byte{txscript.OP_TRUE},
				blockHeight: 1,
			})
			if err != nil {
				return err
			}
		}
		return nil
	}))
	interrupt = make(chan struct{})
	chain.db = &rebuildInterruptDB{DB: db, interrupt: interrupt}
	require.ErrorIs(
		t, chain.maybeRebuildUtxoSet(true, interrupt),
		internal.ErrInterruptRequested,
	)
	countEntries := func() int {
		t.Helper()
		var count int
		require.NoError(t, db.View(func(tx database.Tx) error {
			bucket := tx.Metadata().Bucket(utxoSetBucketName)
			return bucket.ForEach(func(_, _ []byte) error {
				count++
				return nil
			})
		}))
		return count
	}
	require.Equal(t, 2, countEntries())
	require.NoError(t, db.Close())

	db, err = database.Open("ffldb", path, params.Net)
	require.NoError(t, err)
	defer db.Close()
	chain = newChain(db, false)
	require.Equal(t, 1, countEntries())
	entry, err = chain.FetchUtxoEntry(legitimate)
	require.NoError(t, err)
	require.NotNil(t, entry)
	require.Equal(t, int64(50e8), entry.Amount())
}
