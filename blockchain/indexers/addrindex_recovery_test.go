// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// interruptAddrUpdateDB wraps a database and closes interrupt after the first
// database transaction that commits through its Update.
type interruptAddrUpdateDB struct {
	database.DB
	interrupt chan struct{}
	done      bool
}

// Update passes the call to the wrapped database and closes interrupt after the
// first database transaction that commits.
//
// This is part of the database.DB interface.
func (db *interruptAddrUpdateDB) Update(fn func(database.Tx) error) error {
	if err := db.DB.Update(fn); err != nil {
		return err
	}
	if !db.done {
		close(db.interrupt)
		db.done = true
	}
	return nil
}

// failAddrFlushDB wraps a database and fails calls to Flush with err after
// allowing skip flushes to pass through to the wrapped database.
type failAddrFlushDB struct {
	database.DB
	err  error
	skip int
}

// Flush passes through the first skip calls and returns err thereafter.
//
// This is part of the addrBuildDBFlusher interface.
func (db *failAddrFlushDB) Flush() error {
	if db.skip > 0 {
		db.skip--
		return flushAddrIndexDB(db.DB)
	}
	return db.err
}

// requireAddrFastBuildMarker asserts whether idxtips holds addrFastBuildMarker
// for addrIndexKey.
func requireAddrFastBuildMarker(t *testing.T, db database.DB, want bool) {
	t.Helper()
	var got bool
	require.NoError(t, db.View(func(dbTx database.Tx) error {
		got = dbHasAddrFastBuildMarker(dbTx)
		return nil
	}))
	require.Equal(t, want, got, "unfinished fast-build marker")
}

// noAddrFlushDB wraps a database and leaves out its Flush method, so it is a
// database that cannot flush pending writes.
type noAddrFlushDB struct {
	database.DB
}

// interruptedAddrBuild holds the data directory, database and chain of the
// interrupted address index fast build that setupInterruptedAddrBuild leaves,
// and the genesis address.
type interruptedAddrBuild struct {
	rootDir string
	db      database.DB
	chain   *blockchain.BlockChain
	addr    address.Address
}

// setupInterruptedAddrBuild creates a database and a chain holding only the
// genesis block, catches up the transaction index, and leaves an address index
// fast build whose write pass is interrupted after its first database
// transaction.  The scan is complete, the write pass has written the entry for
// the genesis address, and the address index is still uninitialized with its
// staging in place.
func setupInterruptedAddrBuild(t *testing.T) *interruptedAddrBuild {
	t.Helper()

	rootDir := t.TempDir()
	db, err := database.Create(
		"ffldb", filepath.Join(rootDir, "db"), wire.MainNet,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	params := &chaincfg.MainNetParams
	chain, err := blockchain.New(&blockchain.Config{
		DB:          db,
		ChainParams: params,
		TimeSource:  blockchain.NewMedianTime(),
		SigCache:    txscript.NewSigCache(1000),
	})
	require.NoError(t, err)

	txManager := NewManager(db, []Indexer{NewTxIndex(db)})
	require.NoError(t, txManager.Init(chain, nil))

	idx := NewAddrIndexWithDataDir(db, params, rootDir)
	manager := NewManager(db, []Indexer{NewTxIndex(db), idx})
	require.NoError(t, manager.createIndexes())

	stager, _, err := idx.buildAddrIndexRecords(
		chain, addrBuildScanChunkSize, nil,
	)
	require.NoError(t, err)
	require.NoError(t, markAddrBuildUnfinished(db))
	interrupt := make(chan struct{})
	wrappedDB := &interruptAddrUpdateDB{DB: db, interrupt: interrupt}
	writer := &AddrIndex{db: wrappedDB}
	err = writer.writeAddrIndexToDB(
		stager, []uint32{1}, addrBuildWriteBatchBytes, interrupt,
	)
	require.ErrorIs(t, err, errInterruptRequested)
	stager.close()
	requireAddrFastBuildMarker(t, db, true)

	pkScript := params.GenesisBlock.Transactions[0].TxOut[0].PkScript
	_, addrs, _, err := txscript.ExtractPkScriptAddrs(pkScript, params)
	require.NoError(t, err)
	require.Len(t, addrs, 1)

	return &interruptedAddrBuild{
		rootDir: rootDir,
		db:      db,
		chain:   chain,
		addr:    addrs[0],
	}
}

// requireGenesisAddrIndex requires the address index tip to be the genesis
// block, the index to hold one entry for the genesis address, and the build
// directory to be removed.
func requireGenesisAddrIndex(t *testing.T, build *interruptedAddrBuild,
	idx *AddrIndex) {

	t.Helper()
	err := build.db.View(func(dbTx database.Tx) error {
		hash, height, err := dbFetchIndexerTip(dbTx, addrIndexKey)
		if err != nil {
			return err
		}
		genesisHash := chaincfg.MainNetParams.GenesisHash
		if height != 0 || !hash.IsEqual(genesisHash) {
			return fmt.Errorf("address index tip is (%d, %s)",
				height, hash)
		}
		return nil
	})
	require.NoError(t, err)

	// Request two regions, so a second entry for the genesis address fails
	// the length check.
	regions, _, err := idx.TxRegionsForAddress(
		nil, build.addr, 0, 2, false,
	)
	require.NoError(t, err)
	require.Len(t, regions, 1)
	require.True(t, regions[0].Hash.IsEqual(
		chaincfg.MainNetParams.GenesisHash,
	))
	_, exists := AddrIndexFastBuildDir(build.rootDir)
	require.False(t, exists)
}

// requireAddrBuildStaging requires the staging under rootDir to hold a valid
// manifest.
func requireAddrBuildStaging(t *testing.T, rootDir string) {
	t.Helper()
	stagingDir := filepath.Join(rootDir, addrIndexBuildDirName, "staging")
	_, ok := readAddrBuildManifest(stagingDir)
	require.True(t, ok)
}

// TestInterruptedAddrBuildReplay ensures Manager.Init finishes a build whose
// write pass was interrupted after the scan completed.  The resumed build
// repeats the write pass from the checkpointed staging.  It rewrites the
// genesis address, whose entry the interrupted write pass already wrote, and
// the index holds one entry for that address.
func TestInterruptedAddrBuildReplay(t *testing.T) {
	// 1. Make a genesis-only chain with a build cut off after one DB write.
	build := setupInterruptedAddrBuild(t)

	// Check that staging says the scan finished.
	stagingDir := filepath.Join(
		build.rootDir, addrIndexBuildDirName, "staging",
	)
	manifest, ok := readAddrBuildManifest(stagingDir)
	require.True(t, ok)
	require.Equal(t, manifest.TargetHeight, manifest.Completed)

	// 2. Slip a fake address into the staging.  The other checks pass
	// even if the build scans the chain again, but only a build that
	// writes the index from this staging writes the fake address.
	checkpointKey := addCheckpointAddrRecord(t, build.rootDir)

	// 3. Change the transaction location in the entry the interrupted
	// write pass wrote for the genesis address.  Only a write pass that
	// rewrites the address restores it.
	addrKey, err := addrToKey(build.addr)
	require.NoError(t, err)
	genesisKey := keyForLevel(addrKey, 0)
	want := readAddrIndexTestBucket(t, build.db)[genesisKey]
	require.Len(t, want, txEntrySize)
	err = build.db.Update(func(dbTx database.Tx) error {
		bucket := dbTx.Metadata().Bucket(addrIndexKey)
		return bucket.Put(
			genesisKey[:], serializeAddrIndexEntry(1, wire.TxLoc{}),
		)
	})
	require.NoError(t, err)

	// 4. Init finishes the build, repeating the write pass.
	idx := NewAddrIndexWithDataDir(
		build.db, &chaincfg.MainNetParams, build.rootDir,
	)
	manager := NewManager(build.db, []Indexer{NewTxIndex(build.db), idx})
	require.NoError(t, manager.Init(build.chain, nil))

	// 5. Check that the tip is the genesis block, the genesis address has
	// one entry, and staging is gone.
	requireGenesisAddrIndex(t, build, idx)

	// 6. Check that the write pass rewrote the genesis address.
	got := readAddrIndexTestBucket(t, build.db)
	require.Equal(t, want, got[genesisKey])

	// 7. Check that the index holds the fake address, which is only in
	// the checkpointed staging.
	_, ok = got[checkpointKey]
	require.True(t, ok, "checkpoint entry")
}

// TestFastBuildReorgRebuildsAddressIndex ensures Manager.Init drops the address
// index and its staging when the target of an unfinished build is no longer in
// the main chain, which removes the entries the write pass left, and builds the
// address index again.
func TestFastBuildReorgRebuildsAddressIndex(t *testing.T) {
	build := setupInterruptedAddrBuild(t)
	stagingDir := filepath.Join(
		build.rootDir, addrIndexBuildDirName, "staging",
	)
	manifest, ok := readAddrBuildManifest(stagingDir)
	require.True(t, ok)
	manifest.TargetHash = chainhash.Hash{2}
	require.NoError(t, writeAddrBuildManifest(stagingDir, &manifest))

	// Put an entry for an address that is not in the chain, standing in for
	// one the write pass left for a block that is no longer in the main
	// chain.  It must not survive the rebuild.
	var orphanAddrKey [addrKeySize]byte
	orphanAddrKey[1] = 0xff
	orphanKey := keyForLevel(orphanAddrKey, 0)
	err := build.db.Update(func(dbTx database.Tx) error {
		bucket := dbTx.Metadata().Bucket(addrIndexKey)
		return bucket.Put(orphanKey[:], make([]byte, txEntrySize))
	})
	require.NoError(t, err)

	idx := NewAddrIndexWithDataDir(
		build.db, &chaincfg.MainNetParams, build.rootDir,
	)
	manager := NewManager(build.db, []Indexer{NewTxIndex(build.db), idx})
	require.NoError(t, manager.Init(build.chain, nil))
	requireGenesisAddrIndex(t, build, idx)
	_, ok = readAddrIndexTestBucket(t, build.db)[orphanKey]
	require.False(t, ok, "orphaned entry")
}

// TestDropStaleBuildKeepsMainChainBuild ensures an unfinished build whose
// target is in the main chain keeps its staging so that it can resume.
func TestDropStaleBuildKeepsMainChainBuild(t *testing.T) {
	build := setupInterruptedAddrBuild(t)
	idx := NewAddrIndexWithDataDir(
		build.db, &chaincfg.MainNetParams, build.rootDir,
	)
	dropped, err := idx.dropStaleBuild(build.chain, nil)
	require.NoError(t, err)
	require.False(t, dropped)
	requireAddrBuildStaging(t, build.rootDir)
}

// TestStagingForInitializedAddrIndex ensures Manager.Init cleans up leftover
// staging when an older binary dropped and rebuilt the address index (leaving
// addrindexbuild behind on disk), preserves the valid index, and catches up any
// remaining blocks without requiring a drop.
func TestStagingForInitializedAddrIndex(t *testing.T) {
	const target = 10
	c := setupAddrIndexTestChain(t, target)
	txIdx := NewTxIndex(c.db)
	idx := NewAddrIndexWithDataDir(c.db, &chaincfg.MainNetParams, c.rootDir)
	manager := NewManager(c.db, []Indexer{txIdx, idx})
	require.NoError(t, manager.createIndexes())
	c.connect(t, txIdx, 0, target)

	// Build a reference index incrementally for parity comparison.
	c.connect(t, idx, 0, target)
	reference := readAddrIndexTestBucket(t, c.db)

	for _, rebuiltHeight := range []int32{5, target} {
		name := fmt.Sprintf("rebuilt_to_%d", rebuiltHeight)
		t.Run(name, func(t *testing.T) {
			// 1. Leave an interrupted fast build with marker + staging.
			c.resetAddrIndex(t, idx, -1, nil)
			c.interruptBuild(t, 1)

			// 2. Simulate an older binary dropping the address index
			// without knowing about addrindexbuild, then rebuilding
			// incrementally through rebuiltHeight.
			require.NoError(t, DropAddrIndex(c.db, nil))
			requireAddrBuildStaging(t, c.rootDir)
			oldIdx := NewAddrIndex(c.db, &chaincfg.MainNetParams)
			oldMgr := NewManager(c.db, []Indexer{NewTxIndex(c.db), oldIdx})
			require.NoError(t, oldMgr.createIndexes())
			c.connect(t, oldIdx, 0, rebuiltHeight)

			// 3. Upgrade back to NewAddrIndexWithDataDir.  Init must
			// clean up leftover staging and catch up remaining blocks
			// without failing or rebuilding from scratch.
			upgraded := NewAddrIndexWithDataDir(
				c.db, &chaincfg.MainNetParams, c.rootDir,
			)
			counted := &countConnectedAddrIndex{AddrIndex: upgraded}
			mgr := NewManager(c.db, []Indexer{NewTxIndex(c.db), counted})
			require.NoError(t, mgr.Init(c.chain, nil))

			_, exists := AddrIndexFastBuildDir(c.rootDir)
			require.False(t, exists, "leftover staging should be removed")
			require.Equal(t, int(target-rebuiltHeight), counted.connected)
			requireAddrBuildLevels(
				t, readAddrIndexTestBucket(t, c.db), reference,
			)
		})
	}
}

// TestAddrIndexInitCompletedStaging ensures Init removes leftover staging when
// the address index has a valid initialized tip (even with a different hash or
// corrupt manifest), and keeps staging when the index is uninitialized or
// marked as an unfinished fast build.
func TestAddrIndexInitCompletedStaging(t *testing.T) {
	tests := []struct {
		name            string
		height          int32
		hash            chainhash.Hash
		unfinished      bool
		corruptManifest bool
		removeStaging   bool
	}{
		{
			name:          "completed",
			height:        0,
			hash:          *chaincfg.MainNetParams.GenesisHash,
			removeStaging: true,
		},
		{
			name:          "initialized_other_hash",
			height:        0,
			hash:          chainhash.Hash{3},
			removeStaging: true,
		},
		{
			name:            "initialized_invalid_manifest",
			height:          0,
			hash:            *chaincfg.MainNetParams.GenesisHash,
			corruptManifest: true,
			removeStaging:   true,
		},
		{
			name:          "uninitialized",
			height:        -1,
			hash:          chainhash.Hash{},
			removeStaging: false,
		},
		{
			name:          "unfinished_marker",
			unfinished:    true,
			removeStaging: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// 1. Cut a build off after its first DB write.
			build := setupInterruptedAddrBuild(t)

			// 2. Put the desired tip state and flush it.
			if !test.unfinished {
				err := build.db.Update(func(dbTx database.Tx) error {
					return dbPutIndexerTip(dbTx, addrIndexKey,
						&test.hash, test.height)
				})
				require.NoError(t, err)
				require.NoError(t, flushAddrIndexDB(build.db))
			}
			if test.corruptManifest {
				manifestPath := filepath.Join(
					build.rootDir, addrIndexBuildDirName,
					"staging", addrBuildManifestName,
				)
				require.NoError(t, os.WriteFile(
					manifestPath, []byte("not-json"), 0600,
				))
			}

			// 3. Run Init.
			idx := NewAddrIndexWithDataDir(build.db,
				&chaincfg.MainNetParams, build.rootDir)
			require.NoError(t, idx.Init())

			// 4. Verify staging removal and index preservation.
			if test.removeStaging {
				_, exists := AddrIndexFastBuildDir(build.rootDir)
				require.False(t, exists)
				if test.hash.IsEqual(chaincfg.MainNetParams.GenesisHash) {
					requireGenesisAddrIndex(t, build, idx)
				}
			} else {
				requireAddrBuildStaging(t, build.rootDir)
			}
		})
	}
}

// TestAddrIndexInitRemovesUnpublishedStaging ensures Init removes a build
// directory that holds staging.tmp but no staging directory, which a build
// leaves when it stops before it renames staging.tmp to staging.  Init also
// finishes an interrupted removal of the build directory by removing
// addrindexbuild.delete, both next to such a build directory and on its own.
func TestAddrIndexInitRemovesUnpublishedStaging(t *testing.T) {
	// 1. Create addrindexbuild/staging.tmp and addrindexbuild.delete.
	rootDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(
		rootDir, addrIndexBuildDirName, "staging.tmp",
	), 0700))
	require.NoError(t, os.Mkdir(
		filepath.Join(rootDir, addrIndexBuildDirName)+".delete", 0700,
	))

	// 2. Check that Init removes both without using the database.
	idx := NewAddrIndexWithDataDir(nil, nil, rootDir)
	require.NoError(t, idx.Init())
	_, exists := AddrIndexFastBuildDir(rootDir)
	require.False(t, exists)
	deleteDir := filepath.Join(rootDir, addrIndexBuildDirName) + ".delete"
	_, err := os.Stat(deleteDir)
	require.ErrorIs(t, err, os.ErrNotExist)

	// 3. Check that Init removes addrindexbuild.delete on its own too.
	require.NoError(t, os.Mkdir(deleteDir, 0700))
	require.NoError(t, idx.Init())
	_, err = os.Stat(deleteDir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestFastBuildFlushFailureRetainsStaging ensures FastBuild and Init return the
// flush error and keep the staging both when flushing the unfinished marker
// fails (before writing any entries) and when flushing the final index tip
// fails.
func TestFastBuildFlushFailureRetainsStaging(t *testing.T) {
	t.Run("marker_flush_failure", func(t *testing.T) {
		c := setupAddrIndexTestChain(t, 0)
		txIdx := NewTxIndex(c.db)
		require.NoError(t, NewManager(c.db, []Indexer{txIdx}).Init(c.chain, nil))

		flushErr := errors.New("marker flush failure")
		db := &failAddrFlushDB{DB: c.db, err: flushErr, skip: 0}
		idx := NewAddrIndexWithDataDir(db, &chaincfg.MainNetParams, c.rootDir)
		require.NoError(t, NewManager(c.db, []Indexer{idx}).createIndexes())

		require.ErrorIs(t, idx.FastBuild(c.chain, nil), flushErr)
		requireAddrBuildStaging(t, c.rootDir)
		require.Empty(t, readAddrIndexTestBucket(t, c.db))
	})

	t.Run("tip_flush_failure", func(t *testing.T) {
		// 1. Make a genesis-only chain with a build cut off after one DB write.
		build := setupInterruptedAddrBuild(t)

		// 2. Allow the marker flush to succeed, then fail the final tip flush.
		flushErr := errors.New("tip flush failure")
		db := &failAddrFlushDB{DB: build.db, err: flushErr, skip: 1}
		idx := NewAddrIndexWithDataDir(
			db, &chaincfg.MainNetParams, build.rootDir,
		)
		require.ErrorIs(t, idx.FastBuild(build.chain, nil), flushErr)

		// Check that staging is kept, since the tip was not flushed.
		requireAddrBuildStaging(t, build.rootDir)

		// 3. Init sees the initialized tip, but its flush fails too.
		require.ErrorIs(t, idx.Init(), flushErr)
		requireAddrBuildStaging(t, build.rootDir)

		// 4. Once flush succeeds, Init removes staging and keeps the index.
		healthy := NewAddrIndexWithDataDir(
			build.db, &chaincfg.MainNetParams, build.rootDir,
		)
		require.NoError(t, healthy.Init())
		requireGenesisAddrIndex(t, build, healthy)
	})
}

// TestFastBuildFallbackWithoutFlush ensures a database that does not implement
// Flush skips fast builds and falls back to normal incremental catchup without
// creating staging.
func TestFastBuildFallbackWithoutFlush(t *testing.T) {
	const target = 10

	// 1. Make a chain through block 10 and build a reference index.
	c := setupAddrIndexTestChain(t, target)
	txIdx := NewTxIndex(c.db)
	refIdx := NewAddrIndex(c.db, &chaincfg.MainNetParams)
	require.NoError(t, NewManager(c.db, []Indexer{txIdx, refIdx}).Init(c.chain, nil))
	reference := readAddrIndexTestBucket(t, c.db)
	require.NoError(t, DropAddrIndex(c.db, nil))

	// 2. Wrap the DB to omit Flush and initialize via Manager.Init.
	db := &noAddrFlushDB{DB: c.db}
	idx := NewAddrIndexWithDataDir(db, &chaincfg.MainNetParams, c.rootDir)
	counted := &countConnectedAddrIndex{AddrIndex: idx}
	manager := NewManager(db, []Indexer{NewTxIndex(db), counted})

	needed, err := idx.NeedsFastBuild(c.chain)
	require.NoError(t, err)
	require.False(t, needed)

	require.NoError(t, manager.Init(c.chain, nil))

	// 3. Check that incremental catchup connected all 11 blocks, no staging
	// was created, and the resulting index matches the reference.
	require.Equal(t, target+1, counted.connected)
	_, exists := AddrIndexFastBuildDir(c.rootDir)
	require.False(t, exists)
	requireAddrBuildLevels(t, readAddrIndexTestBucket(t, c.db), reference)
}

// TestFastBuildFallbackWithoutFlushWithStaging ensures a database without
// Flush does not brick on startup or restart when scan-only or leftover
// staging exists on disk (including after a reorg or with a corrupt scan
// manifest), while still leaving leftover staging intact instead of deleting
// without flushing.
func TestFastBuildFallbackWithoutFlushWithStaging(t *testing.T) {
	t.Run("scan_only_then_restart", func(t *testing.T) {
		c := setupAddrIndexTestChain(t, 10)
		txIdx := NewTxIndex(c.db)
		idx := NewAddrIndexWithDataDir(c.db, &chaincfg.MainNetParams, c.rootDir)
		require.NoError(t, NewManager(c.db, []Indexer{txIdx, idx}).createIndexes())
		c.connect(t, txIdx, 0, 10)

		stager, _, err := idx.buildAddrIndexRecords(
			c.chain, addrBuildScanChunkSize, nil,
		)
		require.NoError(t, err)
		stager.close()

		noFlushDB := &noAddrFlushDB{DB: c.db}
		mgr1 := NewManager(noFlushDB, []Indexer{
			NewTxIndex(noFlushDB),
			NewAddrIndexWithDataDir(noFlushDB, &chaincfg.MainNetParams, c.rootDir),
		})
		require.NoError(t, mgr1.Init(c.chain, nil))

		// Second startup sees an initialized index with leftover staging
		// on disk and must still succeed cleanly.
		mgr2 := NewManager(noFlushDB, []Indexer{
			NewTxIndex(noFlushDB),
			NewAddrIndexWithDataDir(noFlushDB, &chaincfg.MainNetParams, c.rootDir),
		})
		require.NoError(t, mgr2.Init(c.chain, nil))
		requireAddrBuildStaging(t, c.rootDir)
	})

	t.Run("initialized_with_leftover_staging", func(t *testing.T) {
		c := setupAddrIndexTestChain(t, 10)
		txIdx := NewTxIndex(c.db)
		idx := NewAddrIndexWithDataDir(c.db, &chaincfg.MainNetParams, c.rootDir)
		require.NoError(t, NewManager(c.db, []Indexer{txIdx, idx}).createIndexes())
		c.connect(t, txIdx, 0, 10)
		c.interruptBuild(t, 1)

		// Simulate older binary dropping and rebuilding the index.
		require.NoError(t, DropAddrIndex(c.db, nil))
		require.NoError(t, NewManager(c.db, []Indexer{
			NewTxIndex(c.db), NewAddrIndex(c.db, &chaincfg.MainNetParams),
		}).Init(c.chain, nil))

		noFlushDB := &noAddrFlushDB{DB: c.db}
		mgr := NewManager(noFlushDB, []Indexer{
			NewTxIndex(noFlushDB),
			NewAddrIndexWithDataDir(noFlushDB, &chaincfg.MainNetParams, c.rootDir),
		})
		require.NoError(t, mgr.Init(c.chain, nil))
		requireAddrBuildStaging(t, c.rootDir)
	})

	t.Run("reorged_scan_only_staging", func(t *testing.T) {
		c := setupAddrIndexTestChain(t, 5)
		txIdx := NewTxIndex(c.db)
		idx := NewAddrIndexWithDataDir(c.db, &chaincfg.MainNetParams, c.rootDir)
		require.NoError(t, NewManager(c.db, []Indexer{txIdx, idx}).createIndexes())
		c.connect(t, txIdx, 0, 5)

		stager, _, err := idx.buildAddrIndexRecords(
			c.chain, addrBuildScanChunkSize, nil,
		)
		require.NoError(t, err)
		stager.close()

		stagingDir := filepath.Join(c.rootDir, addrIndexBuildDirName, "staging")
		manifest, ok := readAddrBuildManifest(stagingDir)
		require.True(t, ok)
		manifest.TargetHash = chainhash.Hash{0xaa}
		require.NoError(t, writeAddrBuildManifest(stagingDir, &manifest))

		noFlushDB := &noAddrFlushDB{DB: c.db}
		for i := 0; i < 2; i++ {
			mgr := NewManager(noFlushDB, []Indexer{
				NewTxIndex(noFlushDB),
				NewAddrIndexWithDataDir(noFlushDB, &chaincfg.MainNetParams, c.rootDir),
			})
			require.NoError(t, mgr.Init(c.chain, nil))
		}
	})

	t.Run("corrupt_scan_only_manifest", func(t *testing.T) {
		c := setupAddrIndexTestChain(t, 5)
		txIdx := NewTxIndex(c.db)
		idx := NewAddrIndexWithDataDir(c.db, &chaincfg.MainNetParams, c.rootDir)
		require.NoError(t, NewManager(c.db, []Indexer{txIdx, idx}).createIndexes())
		c.connect(t, txIdx, 0, 5)

		stager, _, err := idx.buildAddrIndexRecords(
			c.chain, addrBuildScanChunkSize, nil,
		)
		require.NoError(t, err)
		stager.close()

		manifestPath := filepath.Join(
			c.rootDir, addrIndexBuildDirName, "staging", addrBuildManifestName,
		)
		require.NoError(t, os.WriteFile(manifestPath, []byte("bad"), 0600))

		noFlushDB := &noAddrFlushDB{DB: c.db}
		mgr := NewManager(noFlushDB, []Indexer{
			NewTxIndex(noFlushDB),
			NewAddrIndexWithDataDir(noFlushDB, &chaincfg.MainNetParams, c.rootDir),
		})
		require.NoError(t, mgr.Init(c.chain, nil))
	})
}

// TestUnfinishedFastBuildRejectedByOlderAndIncremental ensures that once the
// write pass starts, the short marker in idxtips causes dbFetchIndexerTip (and
// thus older btcd binaries), NewAddrIndex callers, and non-flushing databases
// to fail explicitly instead of silently corrupting partial entries, while
// DropAddrIndex still cleans up the index.  Interrupting during the scan phase
// leaves the database untouched so incremental callers can still build cleanly.
func TestUnfinishedFastBuildRejectedByOlderAndIncremental(t *testing.T) {
	t.Run("write_pass_interrupted", func(t *testing.T) {
		build := setupInterruptedAddrBuild(t)

		// 1. Older btcd calls dbFetchIndexerTip directly and fails with
		// database.ErrCorruption.
		var dbErr database.Error
		err := build.db.View(func(dbTx database.Tx) error {
			_, _, fetchErr := dbFetchIndexerTip(dbTx, addrIndexKey)
			return fetchErr
		})
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)

		// 2. NewAddrIndex (embedder without dataDir) fails explicitly in
		// Manager.Init instead of silently running ConnectBlock over
		// partial entries.
		incIdx := NewAddrIndex(build.db, &chaincfg.MainNetParams)
		incMgr := NewManager(build.db, []Indexer{NewTxIndex(build.db), incIdx})
		err = incMgr.Init(build.chain, nil)
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)

		// 3. A non-flushing DB wrapper also fails explicitly rather than
		// falling back to incremental catchup over partial entries.
		noFlushDB := &noAddrFlushDB{DB: build.db}
		noFlushIdx := NewAddrIndexWithDataDir(
			noFlushDB, &chaincfg.MainNetParams, build.rootDir,
		)
		noFlushMgr := NewManager(
			noFlushDB, []Indexer{NewTxIndex(noFlushDB), noFlushIdx},
		)
		err = noFlushMgr.Init(build.chain, nil)
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)

		// 4. Older btcd --dropaddrindex (DropAddrIndex without dataDir)
		// still succeeds and clears the marker, leaving staging behind.
		require.NoError(t, DropAddrIndex(build.db, nil))
		requireAddrFastBuildMarker(t, build.db, false)
		requireAddrBuildStaging(t, build.rootDir)

		// 5. Older btcd / NewAddrIndex can now build cleanly, and a
		// subsequent NewAddrIndexWithDataDir cleans up leftover staging.
		require.NoError(t, incMgr.Init(build.chain, nil))
		upgraded := NewAddrIndexWithDataDir(
			build.db, &chaincfg.MainNetParams, build.rootDir,
		)
		upgradedMgr := NewManager(
			build.db, []Indexer{NewTxIndex(build.db), upgraded},
		)
		require.NoError(t, upgradedMgr.Init(build.chain, nil))
		requireGenesisAddrIndex(t, build, upgraded)
	})

	t.Run("scan_interrupted", func(t *testing.T) {
		c := setupAddrIndexTestChain(t, 5)
		txIdx := NewTxIndex(c.db)
		idx := NewAddrIndexWithDataDir(c.db, &chaincfg.MainNetParams, c.rootDir)
		require.NoError(t, NewManager(c.db, []Indexer{txIdx, idx}).createIndexes())
		c.connect(t, txIdx, 0, 5)

		// Complete only the scan phase (no write pass, no marker).
		stager, _, err := idx.buildAddrIndexRecords(
			c.chain, addrBuildScanChunkSize, nil,
		)
		require.NoError(t, err)
		stager.close()
		requireAddrFastBuildMarker(t, c.db, false)
		require.Empty(t, readAddrIndexTestBucket(t, c.db))

		// NewAddrIndex (or an older btcd) builds cleanly from height 0,
		// and upgrading back cleans up the leftover scan staging.
		incIdx := NewAddrIndex(c.db, &chaincfg.MainNetParams)
		require.NoError(t, NewManager(c.db, []Indexer{NewTxIndex(c.db), incIdx}).Init(c.chain, nil))
		requireAddrBuildStaging(t, c.rootDir)

		upgraded := NewAddrIndexWithDataDir(c.db, &chaincfg.MainNetParams, c.rootDir)
		require.NoError(t, NewManager(c.db, []Indexer{NewTxIndex(c.db), upgraded}).Init(c.chain, nil))
		_, exists := AddrIndexFastBuildDir(c.rootDir)
		require.False(t, exists)
	})
}

// TestUnfinishedFastBuildWithoutStagingFails ensures an unfinished fast-build
// marker whose staging directory was removed fails explicitly instead of
// rebuilding over potentially orphaned partial entries, and recovers after
// DropAddrIndexWithDataDir.
func TestUnfinishedFastBuildWithoutStagingFails(t *testing.T) {
	build := setupInterruptedAddrBuild(t)
	require.NoError(t, removeAddrIndexBuildDir(build.rootDir))

	idx := NewAddrIndexWithDataDir(
		build.db, &chaincfg.MainNetParams, build.rootDir,
	)
	manager := NewManager(build.db, []Indexer{NewTxIndex(build.db), idx})
	require.ErrorContains(t, manager.Init(build.chain, nil), "without staging")
	require.ErrorContains(t, idx.FastBuild(build.chain, nil), "without staging")

	require.NoError(t, DropAddrIndexWithDataDir(build.db, build.rootDir, nil))
	require.NoError(t, manager.Init(build.chain, nil))
	requireGenesisAddrIndex(t, build, idx)
}

// indexDropInProgress reports whether the index with key idxKey has a drop in
// progress.
func indexDropInProgress(t *testing.T, db database.DB, idxKey []byte) bool {
	t.Helper()
	var dropping bool
	require.NoError(t, db.View(func(dbTx database.Tx) error {
		tips := dbTx.Metadata().Bucket(indexTipsBucketName)
		dropping = tips.Get(indexDropKey(idxKey)) != nil
		return nil
	}))
	return dropping
}

// TestInterruptedIndexDrops ensures DropAddrIndexWithDataDir and
// DropTxIndexWithDataDir honor an already-closed interrupt without mutating
// staging or the database, and that interrupting mid-drop (after staging is
// removed) leaves dtxbyaddridx set so Manager.Init finishes the drop via plain
// dropIndex and rebuilds cleanly without pre-drop corrupt manifests, truncated
// shards, or poisoned records surviving.  It also ensures interrupting
// DropTxIndexWithDataDir during the transaction index drop has already removed
// address build staging.
func TestInterruptedIndexDrops(t *testing.T) {
	drops := []struct {
		name string
		drop func(database.DB, string, <-chan struct{}) error
	}{
		{name: "address_index", drop: DropAddrIndexWithDataDir},
		{name: "transaction_index", drop: DropTxIndexWithDataDir},
	}

	for _, dc := range drops {
		t.Run("already_interrupted/"+dc.name, func(t *testing.T) {
			build := setupInterruptedAddrBuild(t)
			interrupt := make(chan struct{})
			close(interrupt)
			require.ErrorIs(t, dc.drop(
				build.db, build.rootDir, interrupt,
			), errInterruptRequested)
			requireAddrBuildStaging(t, build.rootDir)
			require.False(t, indexDropInProgress(
				t, build.db, addrIndexKey,
			))
			require.False(t, indexDropInProgress(
				t, build.db, txIndexKey,
			))
		})
	}

	scenarios := []struct {
		name   string
		mutate func(t *testing.T, rootDir string) *[levelKeySize]byte
	}{
		{
			name: "corrupt_manifest",
			mutate: func(t *testing.T, rootDir string) *[levelKeySize]byte {
				manifestPath := filepath.Join(
					rootDir, addrIndexBuildDirName,
					"staging", addrBuildManifestName,
				)
				require.NoError(t, os.WriteFile(
					manifestPath, []byte("not-json"), 0600,
				))
				return nil
			},
		},
		{
			name: "truncated_shard",
			mutate: func(t *testing.T, rootDir string) *[levelKeySize]byte {
				stagingDir := filepath.Join(
					rootDir, addrIndexBuildDirName, "staging",
				)
				manifest, ok := readAddrBuildManifest(stagingDir)
				require.True(t, ok)
				truncated := false
				for shard, size := range manifest.ShardSizes {
					if size > 0 {
						path := addrStagingShardPath(stagingDir, shard)
						require.NoError(t, os.Truncate(path, 0))
						truncated = true
						break
					}
				}
				require.True(t, truncated, "expected non-empty shard")
				return nil
			},
		},
		{
			name: "poisoned_record",
			mutate: func(t *testing.T, rootDir string) *[levelKeySize]byte {
				key := addCheckpointAddrRecord(t, rootDir)
				return &key
			},
		},
	}

	for _, dc := range drops {
		for _, sc := range scenarios {
			name := "mid_drop/" + dc.name + "/" + sc.name
			t.Run(name, func(t *testing.T) {
				build := setupInterruptedAddrBuild(t)
				poisonKey := sc.mutate(t, build.rootDir)

				// Interrupt right after dropIndex marks dtxbyaddridx
				// (Update 1), simulating Ctrl-C mid-drop.
				interrupt := make(chan struct{})
				wrappedDB := &interruptAddrWriteDB{
					DB: build.db, interrupt: interrupt, remaining: 1,
				}
				require.ErrorIs(t, dc.drop(
					wrappedDB, build.rootDir, interrupt,
				), errInterruptRequested)
				require.True(t, indexDropInProgress(
					t, build.db, addrIndexKey,
				))
				require.False(t, indexDropInProgress(
					t, build.db, txIndexKey,
				))
				_, exists := AddrIndexFastBuildDir(build.rootDir)
				require.False(t, exists,
					"staging should be removed before DB drop")

				idx := NewAddrIndexWithDataDir(
					build.db, &chaincfg.MainNetParams, build.rootDir,
				)
				manager := NewManager(build.db, []Indexer{
					NewTxIndex(build.db), idx,
				})
				require.NoError(t, manager.Init(build.chain, nil))
				require.False(t, indexDropInProgress(
					t, build.db, addrIndexKey,
				))
				requireGenesisAddrIndex(t, build, idx)
				if poisonKey != nil {
					_, poisoned := readAddrIndexTestBucket(
						t, build.db,
					)[*poisonKey]
					require.False(t, poisoned,
						"pre-drop poisoned record survived")
				}
			})
		}
	}

	// Interrupting DropTxIndexWithDataDir during the txIndex drop (after
	// DropAddrIndexWithDataDir finishes) must already have removed address
	// staging so poisoned records cannot survive when Manager.Init resumes
	// the txIndex drop.
	t.Run("txindex_drop_interrupted_after_addr_drop", func(t *testing.T) {
		build := setupInterruptedAddrBuild(t)
		poisonKey := addCheckpointAddrRecord(t, build.rootDir)

		// Count updates during DropTxIndexWithDataDir:
		// 1: mark dtxbyaddridx
		// 2: delete keys in txbyaddridx
		// 3: delete txbyaddridx bucket
		// 4: delete idxtips[txbyaddridx] and dtxbyaddridx
		// 5: mark dtxbyhashidx (first txIndex drop update -> interrupt!)
		interrupt := make(chan struct{})
		wrappedDB := &interruptAddrWriteDB{
			DB: build.db, interrupt: interrupt, remaining: 5,
		}
		err := DropTxIndexWithDataDir(wrappedDB, build.rootDir, interrupt)
		require.ErrorIs(t, err, errInterruptRequested)
		require.False(t, indexDropInProgress(t, build.db, addrIndexKey))
		require.True(t, indexDropInProgress(t, build.db, txIndexKey))

		_, exists := AddrIndexFastBuildDir(build.rootDir)
		require.False(t, exists)

		idx := NewAddrIndexWithDataDir(
			build.db, &chaincfg.MainNetParams, build.rootDir,
		)
		manager := NewManager(build.db, []Indexer{
			NewTxIndex(build.db), idx,
		})
		require.NoError(t, manager.Init(build.chain, nil))
		requireGenesisAddrIndex(t, build, idx)
		_, poisoned := readAddrIndexTestBucket(t, build.db)[poisonKey]
		require.False(t, poisoned, "pre-drop poisoned record survived")
	})
}

// TestCrashBetweenStagingRemovalAndDBDropSafe ensures that a crash after
// removeAddrIndexBuildDir and before dtxbyaddridx is persisted leaves the
// durable addrFastBuildMarker protecting older binaries, NewAddrIndex, and
// NewAddrIndexWithDataDir from silent corruption, and recovers cleanly via
// DropAddrIndexWithDataDir.
func TestCrashBetweenStagingRemovalAndDBDropSafe(t *testing.T) {
	build := setupInterruptedAddrBuild(t)

	// Simulate crashing after staging removal before DropAddrIndex writes
	// dtxbyaddridx to disk.
	require.NoError(t, removeAddrIndexBuildDir(build.rootDir))
	requireAddrFastBuildMarker(t, build.db, true)
	require.False(t, indexDropInProgress(t, build.db, addrIndexKey))

	var dbErr database.Error
	err := build.db.View(func(dbTx database.Tx) error {
		_, _, fetchErr := dbFetchIndexerTip(dbTx, addrIndexKey)
		return fetchErr
	})
	require.ErrorAs(t, err, &dbErr)
	require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)

	incMgr := NewManager(build.db, []Indexer{
		NewTxIndex(build.db), NewAddrIndex(build.db, &chaincfg.MainNetParams),
	})
	err = incMgr.Init(build.chain, nil)
	require.ErrorAs(t, err, &dbErr)
	require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)

	idx := NewAddrIndexWithDataDir(
		build.db, &chaincfg.MainNetParams, build.rootDir,
	)
	mgr := NewManager(build.db, []Indexer{NewTxIndex(build.db), idx})
	require.ErrorContains(t, mgr.Init(build.chain, nil), "without staging")

	require.NoError(t, DropAddrIndexWithDataDir(build.db, build.rootDir, nil))
	require.NoError(t, mgr.Init(build.chain, nil))
	requireGenesisAddrIndex(t, build, idx)
}

// TestDropWithoutFlushRecovers ensures DropAddrIndexWithDataDir and
// DropTxIndexWithDataDir succeed on a database that does not implement Flush
// (both when dropping an unfinished fast build and when removing leftover
// staging for an already-dropped index), allowing incremental catchup to
// rebuild cleanly.  It also ensures noAddrFlushDB returns ErrCorruption
// consistently when an unfinished marker exists without staging.
func TestDropWithoutFlushRecovers(t *testing.T) {
	drops := []struct {
		name string
		drop func(database.DB, string, <-chan struct{}) error
	}{
		{name: "address_index", drop: DropAddrIndexWithDataDir},
		{name: "transaction_index", drop: DropTxIndexWithDataDir},
	}
	for _, dc := range drops {
		t.Run(dc.name, func(t *testing.T) {
			build := setupInterruptedAddrBuild(t)
			noFlushDB := &noAddrFlushDB{DB: build.db}

			idx := NewAddrIndexWithDataDir(
				noFlushDB, &chaincfg.MainNetParams, build.rootDir,
			)
			mgr := NewManager(noFlushDB, []Indexer{
				NewTxIndex(noFlushDB), idx,
			})
			var dbErr database.Error
			err := mgr.Init(build.chain, nil)
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)

			require.NoError(t, dc.drop(noFlushDB, build.rootDir, nil))
			_, exists := AddrIndexFastBuildDir(build.rootDir)
			require.False(t, exists)

			require.NoError(t, mgr.Init(build.chain, nil))
			requireGenesisAddrIndex(t, build, idx)
		})
	}

	t.Run("already_dropped_removes_leftover_staging", func(t *testing.T) {
		build := setupInterruptedAddrBuild(t)
		require.NoError(t, DropAddrIndex(build.db, nil))
		requireAddrBuildStaging(t, build.rootDir)

		noFlushDB := &noAddrFlushDB{DB: build.db}
		require.NoError(t, DropAddrIndexWithDataDir(
			noFlushDB, build.rootDir, nil,
		))
		_, exists := AddrIndexFastBuildDir(build.rootDir)
		require.False(t, exists)
	})

	t.Run("marker_without_staging_consistent", func(t *testing.T) {
		build := setupInterruptedAddrBuild(t)
		require.NoError(t, removeAddrIndexBuildDir(build.rootDir))
		noFlushDB := &noAddrFlushDB{DB: build.db}
		idx := NewAddrIndexWithDataDir(
			noFlushDB, &chaincfg.MainNetParams, build.rootDir,
		)
		mgr := NewManager(noFlushDB, []Indexer{NewTxIndex(noFlushDB), idx})
		var dbErr database.Error
		err := mgr.Init(build.chain, nil)
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
	})
}

// TestEmptyDataDirDisablesStaging ensures AddrIndexFastBuildDir,
// DropAddrIndexWithDataDir, DropTxIndexWithDataDir, and the staging removal
// helpers do not probe or modify ./addrindexbuild in the current working
// directory and do not fail when dataDir is empty or missing.
func TestEmptyDataDirDisablesStaging(t *testing.T) {
	cwd := t.TempDir()
	cwdBuildDir := filepath.Join(cwd, addrIndexBuildDirName)
	cwdDeleteDir := cwdBuildDir + ".delete"
	require.NoError(t, os.Mkdir(cwdBuildDir, 0700))
	require.NoError(t, os.Mkdir(cwdDeleteDir, 0700))

	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(cwd))
	t.Cleanup(func() {
		require.NoError(t, os.Chdir(origDir))
	})

	dir, exists := AddrIndexFastBuildDir("")
	require.Empty(t, dir)
	require.False(t, exists)
	require.NoError(t, removeAddrIndexBuildDeleteDir(""))
	require.NoError(t, removeAddrIndexBuildDir(""))

	drops := []struct {
		name string
		drop func(database.DB, string, <-chan struct{}) error
	}{
		{name: "address_index", drop: DropAddrIndexWithDataDir},
		{name: "transaction_index", drop: DropTxIndexWithDataDir},
	}
	for _, dropCase := range drops {
		t.Run(dropCase.name, func(t *testing.T) {
			build := setupInterruptedAddrBuild(t)
			require.NoError(t, dropCase.drop(build.db, "", nil))

			// CWD directories must remain untouched.
			_, err := os.Stat(cwdBuildDir)
			require.NoError(t, err)
			_, err = os.Stat(cwdDeleteDir)
			require.NoError(t, err)
		})
	}

	t.Run("nonexistent_data_dir", func(t *testing.T) {
		build := setupInterruptedAddrBuild(t)
		missingDir := filepath.Join(t.TempDir(), "does-not-exist")
		require.NoError(t, DropAddrIndexWithDataDir(build.db, missingDir, nil))
	})
}
