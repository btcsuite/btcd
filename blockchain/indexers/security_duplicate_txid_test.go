// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestTxIndexDisconnectDuplicateTxID verifies that a duplicate transaction
// does not prevent both blocks from being disconnected during a reorg.
func TestTxIndexDisconnectDuplicateTxID(t *testing.T) {
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "txindex"),
		wire.MainNet)
	require.NoError(t, err)
	defer db.Close()
	index := NewTxIndex(db)
	require.NoError(t, db.Update(index.Create))

	coinbase := wire.NewMsgTx(wire.TxVersion)
	coinbase.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex},
		SignatureScript:  []byte{txscript.OP_0},
	})
	coinbase.AddTxOut(&wire.TxOut{
		PkScript: []byte{txscript.OP_RETURN},
	})
	first := btcutil.NewBlock(&wire.MsgBlock{
		Header:       wire.BlockHeader{Nonce: 1},
		Transactions: []*wire.MsgTx{coinbase},
	})
	second := btcutil.NewBlock(&wire.MsgBlock{
		Header:       wire.BlockHeader{Nonce: 2},
		Transactions: []*wire.MsgTx{coinbase},
	})

	for _, block := range []*btcutil.Block{first, second} {
		require.NoError(t, db.Update(func(dbTx database.Tx) error {
			return index.ConnectBlock(dbTx, block, nil)
		}))
	}
	txHash := coinbase.TxHash()
	region, err := index.TxBlockRegion(&txHash)
	require.NoError(t, err)
	require.Equal(t, second.Hash(), region.Hash)

	for _, block := range []*btcutil.Block{second, first} {
		require.NoError(t, db.Update(func(dbTx database.Tx) error {
			return index.DisconnectBlock(dbTx, block, nil)
		}))
	}
	region, err = index.TxBlockRegion(&txHash)
	require.NoError(t, err)
	require.Nil(t, region)
}
