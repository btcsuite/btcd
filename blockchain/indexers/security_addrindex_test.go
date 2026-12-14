// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/wire/v2"
)

type rejectNestedViewDB struct {
	database.DB
}

func (db *rejectNestedViewDB) View(func(database.Tx) error) error {
	return errors.New("address lookup opened a nested read transaction")
}

// TestAddrIndexUsesCallerTransaction checks the transaction that the RPC
// handler also uses to fetch the returned block regions.
func TestAddrIndexUsesCallerTransaction(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "db"),
		wire.MainNet)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	idx := NewAddrIndex(&rejectNestedViewDB{DB: db}, params)
	addr, err := address.NewAddressPubKeyHash(make([]byte, 20), params)
	if err != nil {
		t.Fatal(err)
	}
	addrKey, err := addrToKey(addr)
	if err != nil {
		t.Fatal(err)
	}
	blockHash := chainhash.Hash{1}
	region := wire.TxLoc{TxStart: 42, TxLen: 99}
	err = db.Update(func(dbTx database.Tx) error {
		if err := NewTxIndex(db).Create(dbTx); err != nil {
			return err
		}
		if err := idx.Create(dbTx); err != nil {
			return err
		}
		if err := dbPutBlockIDIndexEntry(dbTx, &blockHash, 1); err != nil {
			return err
		}
		return dbPutAddrIndexEntry(
			dbTx.Metadata().Bucket(addrIndexKey), addrKey, 1, region,
		)
	})
	if err != nil {
		t.Fatal(err)
	}

	err = db.View(func(dbTx database.Tx) error {
		regions, skipped, err := idx.TxRegionsForAddress(
			dbTx, addr, 0, 1, false,
		)
		if err != nil {
			return err
		}
		if len(regions) != 1 || skipped != 0 ||
			regions[0].Hash == nil ||
			*regions[0].Hash != blockHash ||
			regions[0].Offset != uint32(region.TxStart) ||
			regions[0].Len != uint32(region.TxLen) {

			return fmt.Errorf("unexpected address lookup result: %v", regions)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
