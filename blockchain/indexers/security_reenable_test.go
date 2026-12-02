// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/fullblocktests"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// TestReenableIndexesAfterReorgOrphanedTip runs a node with the optional
// indexes enabled, restarts it with them disabled while a competing fork
// reorganizes the recorded index tip out of the main chain, and then restarts
// it with the indexes enabled again.  The restart must roll the stale index
// tips back to the main chain and catch them up.
func TestReenableIndexesAfterReorgOrphanedTip(t *testing.T) {
	for _, tc := range []struct {
		name        string
		keepTxIndex bool
	}{
		{name: "all indexes disabled"},
		{name: "transaction index remains enabled", keepTxIndex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runReenableIndexesAfterReorg(t, tc.keepTxIndex)
		})
	}
}

func runReenableIndexesAfterReorg(t *testing.T, keepTxIndex bool) {
	params := &chaincfg.RegressionNetParams

	dbPath := filepath.Join(t.TempDir(), "reenable")
	db, err := database.Create("ffldb", dbPath, wire.MainNet)
	if err != nil {
		t.Fatalf("unable to create test database: %v", err)
	}
	defer db.Close()

	newChain := func(mgr blockchain.IndexManager) (*blockchain.BlockChain,
		error) {

		return blockchain.New(&blockchain.Config{
			DB:           db,
			ChainParams:  params,
			TimeSource:   blockchain.NewMedianTime(),
			SigCache:     txscript.NewSigCache(1000),
			IndexManager: mgr,
		})
	}

	// The same index set and order the server builds for --addrindex.
	newIndexes := func() []Indexer {
		return []Indexer{
			NewTxIndex(db),
			NewAddrIndex(db, params),
			NewCfIndex(db, params),
		}
	}

	// process feeds one generated test instance to the chain the same way
	// TestFullBlocks does.
	process := func(chain *blockchain.BlockChain,
		item fullblocktests.TestInstance) {

		t.Helper()
		switch tst := item.(type) {
		case fullblocktests.AcceptedBlock:
			block := btcutil.NewBlock(tst.Block)
			block.SetHeight(tst.Height)
			_, _, err := chain.ProcessBlock(block, blockchain.BFNone)
			if err != nil {
				t.Fatalf("block %q should have been accepted: %v",
					tst.Name, err)
			}

		case fullblocktests.RejectedBlock:
			block := btcutil.NewBlock(tst.Block)
			block.SetHeight(tst.Height)
			_, _, _ = chain.ProcessBlock(block, blockchain.BFNone)

		case fullblocktests.OrphanOrRejectedBlock:
			block := btcutil.NewBlock(tst.Block)
			block.SetHeight(tst.Height)
			_, _, _ = chain.ProcessBlock(block, blockchain.BFNone)
		}
	}

	tests, err := fullblocktests.Generate(false)
	if err != nil {
		t.Fatalf("failed to generate tests: %v", err)
	}

	// Locate the group that accepts b41 to the main chain.  It spends
	// outputs other than coinbase ones and is reorganized out by the
	// b42/b43 fork that follows it.
	b41Group := -1
	for i := 0; i < len(tests) && b41Group == -1; i++ {
		for _, item := range tests[i] {
			tst, ok := item.(fullblocktests.AcceptedBlock)
			if ok && tst.Name == "b41" && tst.IsMainChain {
				b41Group = i
				break
			}
		}
	}
	if b41Group == -1 {
		t.Fatalf("generated tests do not accept b41 to the main chain")
	}
	var b39Hash chainhash.Hash
	var p2shScript []byte
	for _, group := range tests {
		for _, item := range group {
			tst, ok := item.(fullblocktests.AcceptedBlock)
			if ok && tst.Name == "b39" {
				b39Hash = tst.Block.BlockHash()
				p2shScript = tst.Block.Transactions[2].TxOut[2].PkScript
			}
		}
	}
	if p2shScript == nil {
		t.Fatal("generated tests do not include b39 P2SH output")
	}
	_, addrs, _, err := txscript.ExtractPkScriptAddrs(p2shScript, params)
	if err != nil || len(addrs) != 1 {
		t.Fatalf("cannot extract b39 P2SH address: %v", err)
	}

	// Step 1: run with the indexes enabled until b41 is the chain tip.
	chain, err := newChain(NewManager(db, newIndexes()))
	if err != nil {
		t.Fatalf("failed to create chain with indexes: %v", err)
	}
	for i := 0; i <= b41Group; i++ {
		for _, item := range tests[i] {
			process(chain, item)
		}
	}
	staleTip := chain.BestSnapshot().Hash
	staleBlock, err := chain.BlockByHash(&staleTip)
	if err != nil {
		t.Fatalf("unable to load stale index tip: %v", err)
	}
	staleTxHash := staleBlock.Transactions()[1].Hash()
	if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
		t.Fatalf("failed to flush utxo cache: %v", err)
	}
	for _, indexer := range newIndexes() {
		hash, _ := fetchIndexTip(t, db, indexer)
		if *hash != staleTip {
			t.Fatalf("%s tip is %v, want %v", indexer.Name(), hash,
				staleTip)
		}
	}

	// Step 2: restart with the indexes disabled and let the competing fork
	// reorganize the recorded index tip out of the main chain.
	var disabledManager blockchain.IndexManager
	if keepTxIndex {
		disabledManager = NewManager(db, []Indexer{
			NewTxIndex(db), NewCfIndex(db, params),
		})
	}
	chain, err = newChain(disabledManager)
	if err != nil {
		t.Fatalf("failed to create chain with address index disabled: %v", err)
	}
	for i := b41Group + 1; i < len(tests); i++ {
		for _, item := range tests[i] {
			process(chain, item)
		}
		if !chain.MainChainHasBlock(&staleTip) {
			break
		}
	}
	if chain.MainChainHasBlock(&staleTip) {
		t.Fatalf("failed to orphan the recorded index tip")
	}
	if err := chain.FlushUtxoCache(blockchain.FlushRequired); err != nil {
		t.Fatalf("failed to flush utxo cache: %v", err)
	}

	// Step 3: restart with the indexes enabled again.  Rolling the stale
	// tips back must not need the spend journal entries the reorg removed.
	chain, err = newChain(NewManager(db, newIndexes()))
	if err != nil {
		t.Fatalf("restart with the indexes re-enabled after a reorg "+
			"orphaned their tip failed: %v", err)
	}

	// Every index must have been rolled back and caught up to the tip.
	best := chain.BestSnapshot()
	for _, indexer := range newIndexes() {
		hash, height := fetchIndexTip(t, db, indexer)
		if *hash != best.Hash || height != best.Height {
			t.Fatalf("%s tip is %v (height %d), want %v (height %d)",
				indexer.Name(), hash, height, best.Hash,
				best.Height)
		}
	}

	// The transaction and filter indexes must also remove the orphaned
	// block and retain entries for the replacement chain.
	bestBlock, err := chain.BlockByHash(&best.Hash)
	if err != nil {
		t.Fatalf("unable to load replacement tip: %v", err)
	}
	bestCoinbaseHash := bestBlock.Transactions()[0].Hash()
	txIndex := NewTxIndex(db)
	region, err := txIndex.TxBlockRegion(staleTxHash)
	if err != nil || region != nil {
		t.Fatalf("orphaned transaction region = %v, err = %v", region, err)
	}
	region, err = txIndex.TxBlockRegion(bestCoinbaseHash)
	if err != nil || region == nil || *region.Hash != best.Hash {
		t.Fatalf("replacement transaction region = %v, err = %v",
			region, err)
	}
	cfIndex := NewCfIndex(db, params)
	staleFilter, err := cfIndex.FilterByBlockHash(
		&staleTip, wire.GCSFilterRegular,
	)
	if err != nil || staleFilter != nil {
		t.Fatalf("orphaned block filter = %x, err = %v", staleFilter, err)
	}
	bestFilter, err := cfIndex.FilterByBlockHash(
		&best.Hash, wire.GCSFilterRegular,
	)
	if err != nil || bestFilter == nil {
		t.Fatalf("replacement block filter = %x, err = %v", bestFilter, err)
	}

	// The address index must retain confirmed b39 entries without
	// retaining entries from the orphaned b41 block.
	regions, _, err := NewAddrIndex(db, params).TxRegionsForAddress(
		nil, addrs[0], 0, 10000, false,
	)
	if err != nil {
		t.Fatalf("querying rebuilt address index failed: %v", err)
	}
	var foundB39 bool
	for _, region := range regions {
		if *region.Hash == staleTip {
			t.Fatalf("address index retained orphaned b41 entry")
		}
		if *region.Hash == b39Hash {
			foundB39 = true
		}
	}
	if !foundB39 {
		t.Fatal("address index lost the confirmed b39 entry")
	}
}

// fetchIndexTip returns the recorded tip of the passed index.
func fetchIndexTip(t *testing.T, db database.DB,
	indexer Indexer) (*chainhash.Hash, int32) {

	t.Helper()

	var hash *chainhash.Hash
	var height int32
	err := db.View(func(dbTx database.Tx) error {
		var err error
		hash, height, err = dbFetchIndexerTip(dbTx, indexer.Key())
		return err
	})
	if err != nil {
		t.Fatalf("failed to fetch %s tip: %v", indexer.Name(), err)
	}

	return hash, height
}

// TestResumeAddressIndexDropAfterBucketRemoval checks the crash window after
// the index bucket is deleted but before its tip and drop marker are cleared.
func TestResumeAddressIndexDropAfterBucketRemoval(t *testing.T) {
	db := createDropIndexTestDB(t, addrIndexKey)
	err := db.Update(func(dbTx database.Tx) error {
		meta := dbTx.Metadata()
		indexes := meta.Bucket(indexTipsBucketName)
		if err := indexes.Put(indexDropKey(addrIndexKey), addrIndexKey); err != nil {
			return err
		}
		return meta.DeleteBucket(addrIndexKey)
	})
	if err != nil {
		t.Fatalf("unable to prepare interrupted address index drop: %v", err)
	}

	manager := NewManager(db, []Indexer{
		NewAddrIndex(db, &chaincfg.RegressionNetParams),
	})
	if err := manager.maybeFinishDrops(nil); err != nil {
		t.Fatalf("unable to finish interrupted address index drop: %v", err)
	}

	var tipExists, markerExists bool
	err = db.View(func(dbTx database.Tx) error {
		indexes := dbTx.Metadata().Bucket(indexTipsBucketName)
		tipExists = indexes.Get(addrIndexKey) != nil
		markerExists = indexes.Get(indexDropKey(addrIndexKey)) != nil
		return nil
	})
	if err != nil {
		t.Fatalf("unable to inspect completed drop: %v", err)
	}
	if tipExists || markerExists {
		t.Fatalf("interrupted drop left tip=%v marker=%v", tipExists,
			markerExists)
	}
}

// TestResumeTxIndexDropAfterBucketRemoval checks the crash window after
// the transaction and block ID buckets are deleted but before the drop
// marker and index tip are cleared.
func TestResumeTxIndexDropAfterBucketRemoval(t *testing.T) {
	db := createDropIndexTestDB(t, txIndexKey)
	err := db.Update(func(dbTx database.Tx) error {
		meta := dbTx.Metadata()
		for _, key := range [][]byte{
			idByHashIndexBucketName, hashByIDIndexBucketName,
		} {
			if _, err := meta.CreateBucket(key); err != nil {
				return err
			}
		}
		indexes := meta.Bucket(indexTipsBucketName)
		if err := indexes.Put(indexDropKey(txIndexKey), txIndexKey); err != nil {
			return err
		}
		for _, key := range [][]byte{
			txIndexKey, idByHashIndexBucketName,
			hashByIDIndexBucketName,
		} {
			if err := meta.DeleteBucket(key); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unable to prepare interrupted transaction index drop: %v", err)
	}

	manager := NewManager(db, []Indexer{NewTxIndex(db)})
	if err := manager.maybeFinishDrops(nil); err != nil {
		t.Fatalf("unable to finish interrupted transaction index drop: %v", err)
	}

	var tipExists, markerExists bool
	err = db.View(func(dbTx database.Tx) error {
		indexes := dbTx.Metadata().Bucket(indexTipsBucketName)
		tipExists = indexes.Get(txIndexKey) != nil
		markerExists = indexes.Get(indexDropKey(txIndexKey)) != nil
		return nil
	})
	if err != nil {
		t.Fatalf("unable to inspect completed transaction index drop: %v", err)
	}
	if tipExists || markerExists {
		t.Fatalf("interrupted transaction index drop left tip=%v marker=%v",
			tipExists, markerExists)
	}
}
