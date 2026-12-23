package blockchain

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestLegacySpendRestoresCreatorMetadata(t *testing.T) {
	for _, location := range []string{"view", "database"} {
		t.Run(location, func(t *testing.T) {
			origin := wire.OutPoint{Hash: chainhash.Hash{0x41}, Index: 0}
			sibling := wire.OutPoint{Hash: origin.Hash, Index: 1}
			view := NewUtxoViewpoint()
			siblingEntry := &UtxoEntry{
				amount:      20,
				pkScript:    []byte{txscript.OP_TRUE},
				blockHeight: 50,
				packedFlags: tfCoinBase,
			}
			var db database.DB
			if location == "view" {
				view.entries[sibling] = siblingEntry
			} else {
				var err error
				db, err = database.Create(
					"ffldb", filepath.Join(t.TempDir(), "blocks"), wire.SimNet,
				)
				require.NoError(t, err)
				defer db.Close()
				require.NoError(t, db.Update(func(tx database.Tx) error {
					bucket, err := tx.Metadata().CreateBucketIfNotExists(
						utxoSetBucketName,
					)
					if err != nil {
						return err
					}
					return dbPutUtxoEntry(bucket, sibling, siblingEntry)
				}))
			}

			coinbase := wire.NewMsgTx(wire.TxVersion)
			coinbase.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{
				Index: wire.MaxPrevOutIndex,
			}})
			coinbase.AddTxOut(&wire.TxOut{Value: 50, PkScript: []byte{txscript.OP_TRUE}})
			spender := wire.NewMsgTx(wire.TxVersion)
			spender.AddTxIn(&wire.TxIn{PreviousOutPoint: origin})
			spender.AddTxOut(&wire.TxOut{Value: 10, PkScript: []byte{txscript.OP_TRUE}})
			block := btcutil.NewBlock(&wire.MsgBlock{
				Header:       wire.BlockHeader{PrevBlock: chainhash.Hash{0x42}},
				Transactions: []*wire.MsgTx{coinbase, spender},
			})
			block.SetHeight(150)
			stxos := []SpentTxOut{{
				Amount:   30,
				PkScript: []byte{txscript.OP_TRUE},
			}}

			require.NoError(t, view.disconnectTransactions(db, block, stxos))
			restored := view.LookupEntry(origin)
			require.NotNil(t, restored)
			require.Equal(t, int32(50), restored.BlockHeight())
			require.True(t, restored.IsCoinBase())
		})
	}
}
