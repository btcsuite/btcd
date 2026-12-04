// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
)

// -----------------------------------------------------------------------------
// A fast build writes the address index for the whole main chain at once
// instead of connecting the blocks one at a time.  Manager.Init runs it when
// the address index is uninitialized, after it catches up the indexes before
// the address index, since the write pass reads block IDs from the transaction
// index.  Manager.Init runs inside blockchain.New, so the main chain does not
// change while a build runs.
//
// The scan reads the blocks from the genesis block through the best chain tip,
// which the manifest records as the target, with a pool of workers.  It stages
// one record per address index entry in the addrindexbuild directory under the
// data directory.  A record is the address key followed by the entry in the
// address index value format, except that its block ID field holds the block
// height.  After every addrBuildScanChunkSize blocks the scan syncs the staging
// files and replaces the manifest, which records the completed height and the
// size of each staging file.  A resumed scan truncates a longer staging file to
// its recorded size, and a shorter one is an error.
//
// The write pass reads one shard at a time, sorts its records into chain order,
// replaces each height with the block ID of the block at that height, and
// writes all levels of an address in one database transaction.  The layout
// depends only on the number of entries (see addrLevelEntryCounts), so it
// matches what connecting the blocks one at a time leaves.  Writing an address
// puts every level of its layout, so repeating the write pass after a crash
// gives the same result.
//
// Before the write pass writes any entries into the address index bucket, it
// writes addrFastBuildMarker to the index tips bucket under addrIndexKey and
// flushes the database.  Because the marker is shorter than a serialized index
// tip, older btcd versions and NewAddrIndex callers fail in dbFetchIndexerTip
// instead of silently building on top of partial entries, while dropIndex still
// removes the index because it only checks that the tip key exists.  Because
// the database itself durably marks any unfinished write pass, index drops can
// safely remove staging before dropping the database index without requiring a
// database flush.  Once the write pass completes, the build overwrites the
// marker with the real index tip, flushes the database, and removes the
// staging.  If an older binary dropped and rebuilt the index, Init removes the
// leftover staging once it flushes the initialized index.  When the target of
// an unfinished build is no longer in the main chain, Manager.Init drops the
// index and its staging and the build starts over.
// -----------------------------------------------------------------------------

const addrIndexBuildDirName = "addrindexbuild"

// addrBuildScanChunkSize is the number of blocks the scan stages between
// checkpoints.
const addrBuildScanChunkSize = 50000

// addrFastBuildMarker is stored in the index tips bucket under addrIndexKey
// before a fast build writes any entries into the address index bucket, and
// overwritten with the real index tip once the write pass completes.  It is
// intentionally shorter than a serialized index tip (chainhash.HashSize+4
// bytes) so older btcd versions and incremental NewAddrIndex callers fail in
// dbFetchIndexerTip instead of silently corrupting a partial index.
var addrFastBuildMarker = []byte("fastbuild")

var _ FastBuilder = (*AddrIndex)(nil)
var _ staleBuildDropper = (*AddrIndex)(nil)

// createAddrBuildStager creates the staging directory for a new build.  It
// creates the staging files and the initial manifest in staging.tmp and then
// renames it to staging, so a staging directory always holds a manifest.
func createAddrBuildStager(dataDir string,
	manifest *addrBuildManifest) (*addrStager, error) {

	buildDir := filepath.Join(dataDir, addrIndexBuildDirName)
	if err := os.MkdirAll(buildDir, 0700); err != nil {
		return nil, err
	}
	if err := syncAddrBuildDir(filepath.Dir(buildDir)); err != nil {
		return nil, err
	}

	stagingDir := filepath.Join(buildDir, "staging")
	tmpDir := stagingDir + ".tmp"
	if err := os.Mkdir(tmpDir, 0700); err != nil {
		return nil, err
	}
	stager, err := newAddrStager(tmpDir)
	if err != nil {
		return nil, err
	}
	if err := stager.checkpoint(manifest, nil); err != nil {
		stager.close()
		return nil, err
	}
	stager.close()

	if err := os.Rename(tmpDir, stagingDir); err != nil {
		return nil, err
	}
	if err := syncAddrBuildDir(buildDir); err != nil {
		return nil, err
	}
	stager, err = openAddrStager(stagingDir, manifest, nil)
	if err != nil {
		return nil, err
	}
	return stager, nil
}

// removeAddrIndexBuildDeleteDir removes addrindexbuild.delete, which an
// interrupted removeAddrIndexBuildDir can leave behind, and syncs the data
// directory.  It does nothing when dataDir is empty or addrindexbuild.delete
// does not exist.
func removeAddrIndexBuildDeleteDir(dataDir string) error {
	if dataDir == "" {
		return nil
	}
	deleteDir := filepath.Join(dataDir, addrIndexBuildDirName) + ".delete"
	if _, err := os.Stat(deleteDir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.RemoveAll(deleteDir); err != nil {
		return err
	}
	return syncAddrBuildDir(dataDir)
}

// removeAddrIndexBuildDir removes the build directory.  It first renames the
// directory to addrindexbuild.delete, which the next start removes, so a crash
// during the removal cannot leave a staging directory with some of its files
// gone.  It does nothing when dataDir is empty or neither directory exists.
func removeAddrIndexBuildDir(dataDir string) error {
	if dataDir == "" {
		return nil
	}
	buildDir := filepath.Join(dataDir, addrIndexBuildDirName)
	deleteDir := buildDir + ".delete"
	if err := removeAddrIndexBuildDeleteDir(dataDir); err != nil {
		return err
	}
	if err := os.Rename(buildDir, deleteDir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := syncAddrBuildDir(dataDir); err != nil {
		return err
	}
	if err := os.RemoveAll(deleteDir); err != nil {
		return err
	}
	return syncAddrBuildDir(dataDir)
}

// addrBuildOnMainChain reports whether the build target the manifest records
// is still in the main chain.
func addrBuildOnMainChain(chain *blockchain.BlockChain,
	manifest *addrBuildManifest) bool {

	targetHash, err := chain.BlockHashByHeight(manifest.TargetHeight)
	return err == nil && manifest.TargetHash.IsEqual(targetHash)
}

// addrBuildDBFlusher forces pending writes to the database's backing store.
// The ffldb driver implements it.
type addrBuildDBFlusher interface {
	Flush() error
}

// addrBuildFlusher returns db as an addrBuildDBFlusher, or an error when db
// cannot flush pending writes.
func addrBuildFlusher(db database.DB) (addrBuildDBFlusher, error) {
	flusher, ok := db.(addrBuildDBFlusher)
	if !ok {
		return nil, fmt.Errorf("database %T cannot flush pending "+
			"writes", db)
	}
	return flusher, nil
}

// flushAddrIndexDB makes the database durable before staging is removed.
func flushAddrIndexDB(db database.DB) error {
	flusher, err := addrBuildFlusher(db)
	if err != nil {
		return err
	}
	return flusher.Flush()
}

// dbHasAddrFastBuildMarker reports whether the index tips bucket holds
// addrFastBuildMarker under addrIndexKey.
func dbHasAddrFastBuildMarker(dbTx database.Tx) bool {
	indexesBucket := dbTx.Metadata().Bucket(indexTipsBucketName)
	if indexesBucket == nil {
		return false
	}
	return bytes.Equal(indexesBucket.Get(addrIndexKey), addrFastBuildMarker)
}

// dbPutAddrFastBuildMarker stores addrFastBuildMarker under addrIndexKey in the
// index tips bucket.
func dbPutAddrFastBuildMarker(dbTx database.Tx) error {
	indexesBucket := dbTx.Metadata().Bucket(indexTipsBucketName)
	return indexesBucket.Put(addrIndexKey, addrFastBuildMarker)
}

// dbAddrIndexInitialized reports whether the address index has an initialized
// tip (neither uninitialized at height -1 nor marked with
// addrFastBuildMarker).
func dbAddrIndexInitialized(dbTx database.Tx) (bool, error) {
	if dbHasAddrFastBuildMarker(dbTx) {
		return false, nil
	}
	_, height, err := dbFetchIndexerTip(dbTx, addrIndexKey)
	if err != nil {
		return false, err
	}
	return height >= 0, nil
}

// markAddrBuildUnfinished durably marks the address index tip as an unfinished
// fast build before any entries are written to the address index bucket.
func markAddrBuildUnfinished(db database.DB) error {
	err := db.Update(func(dbTx database.Tx) error {
		return dbPutAddrFastBuildMarker(dbTx)
	})
	if err != nil {
		return err
	}
	return flushAddrIndexDB(db)
}

// hasUnfinishedFastBuild reports whether the database holds
// addrFastBuildMarker for the address index.
func (idx *AddrIndex) hasUnfinishedFastBuild() (bool, error) {
	var unfinished bool
	err := idx.db.View(func(dbTx database.Tx) error {
		unfinished = dbHasAddrFastBuildMarker(dbTx)
		return nil
	})
	return unfinished, err
}

// fastBuildEnabled reports whether the address index has a staging data
// directory and a database that supports flushing pending writes.
func (idx *AddrIndex) fastBuildEnabled() bool {
	if idx.dataDir == "" {
		return false
	}
	_, err := addrBuildFlusher(idx.db)
	return err == nil
}

// cleanLeftoverBuildStaging finishes any interrupted staging removal, removes
// an unpublished build directory that has no staging subdirectory, and removes
// leftover staging once an initialized address index is durable.
func (idx *AddrIndex) cleanLeftoverBuildStaging() error {
	if idx.dataDir == "" {
		return nil
	}
	if err := removeAddrIndexBuildDeleteDir(idx.dataDir); err != nil {
		return err
	}
	buildDir, exists, err := addrIndexBuildDirExists(idx.dataDir)
	if err != nil || !exists {
		return err
	}

	stagingDir := filepath.Join(buildDir, "staging")
	if _, err := os.Stat(stagingDir); err != nil {
		if os.IsNotExist(err) {
			return removeAddrIndexBuildDir(idx.dataDir)
		}
		return err
	}

	var initialized bool
	err = idx.db.View(func(dbTx database.Tx) error {
		var fetchErr error
		initialized, fetchErr = dbAddrIndexInitialized(dbTx)
		return fetchErr
	})
	if err != nil || !initialized {
		return err
	}

	flusher, err := addrBuildFlusher(idx.db)
	if err != nil {
		log.Warnf("Skipping removal of leftover address index build "+
			"staging: %v", err)
		return nil
	}
	if err := flusher.Flush(); err != nil {
		return err
	}
	log.Infof("Removing address index build staging")
	return removeAddrIndexBuildDir(idx.dataDir)
}

// dropStaleBuild drops the address index and its staging when the build target
// is no longer in the main chain, and reports whether it dropped them.  It
// returns an error when the database holds an unfinished fast-build marker
// without staging on disk.  Databases that do not implement Flush skip stale
// build drops so scan-only staging falls back cleanly to incremental catchup
// while an unfinished write-pass marker still fails in dbFetchIndexerTip.
func (idx *AddrIndex) dropStaleBuild(chain *blockchain.BlockChain,
	interrupt <-chan struct{}) (bool, error) {

	if !idx.fastBuildEnabled() {
		return false, nil
	}

	var (
		initialized bool
		unfinished  bool
	)
	err := idx.db.View(func(dbTx database.Tx) error {
		unfinished = dbHasAddrFastBuildMarker(dbTx)
		if unfinished {
			return nil
		}
		var fetchErr error
		initialized, fetchErr = dbAddrIndexInitialized(dbTx)
		return fetchErr
	})
	if err != nil || initialized {
		return false, err
	}

	stagingDir := filepath.Join(
		idx.dataDir, addrIndexBuildDirName, "staging",
	)
	_, err = os.Stat(stagingDir)
	if os.IsNotExist(err) {
		if unfinished {
			return false, fmt.Errorf("address index has an " +
				"unfinished fast build without staging, drop " +
				"the address index before restarting the build")
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}

	manifest, ok := readAddrBuildManifest(stagingDir)
	if !ok {
		return false, fmt.Errorf("address index build checkpoint is " +
			"invalid, drop the address index before restarting " +
			"the build")
	}
	if addrBuildOnMainChain(chain, &manifest) {
		return false, nil
	}

	log.Infof("Rebuilding address index after a chain reorganization")
	if err := DropAddrIndexWithDataDir(
		idx.db, idx.dataDir, interrupt,
	); err != nil {

		return false, err
	}
	return true, nil
}

// addrBuildScanRange returns the first and last heights of the scan chunk of
// chunkSize blocks that follows the completed height, with the last height
// capped at the target.  The first height is past the target once the scan is
// complete.  The heights are int64 so the height after a target at the largest
// int32 height does not overflow.
func addrBuildScanRange(completed, target int32,
	chunkSize int64) (int64, int64) {

	start := int64(completed) + 1
	end := start + chunkSize - 1
	if end > int64(target) {
		end = int64(target)
	}
	return start, end
}

// buildAddrIndexRecords resumes or starts a scan from the genesis block to a
// snapshot of the current chain tip.  The scan stages chunkSize blocks between
// checkpoints.
func (idx *AddrIndex) buildAddrIndexRecords(
	chain *blockchain.BlockChain, chunkSize int64,
	interrupt <-chan struct{}) (*addrStager, addrBuildManifest, error) {

	best := chain.BestSnapshot()
	targetHeight := best.Height
	targetHash := best.Hash
	stagingDir := filepath.Join(
		idx.dataDir, addrIndexBuildDirName, "staging",
	)

	var (
		stager   *addrStager
		manifest addrBuildManifest
	)
	_, err := os.Stat(stagingDir)
	switch {
	case os.IsNotExist(err):
		unfinished, err := idx.hasUnfinishedFastBuild()
		if err != nil {
			return nil, addrBuildManifest{}, err
		}
		if unfinished {
			return nil, addrBuildManifest{}, fmt.Errorf(
				"address index has an unfinished fast build " +
					"without staging")
		}
		manifest = addrBuildManifest{
			Completed:    -1,
			TargetHeight: targetHeight,
			TargetHash:   targetHash,
		}
		stager, err = createAddrBuildStager(idx.dataDir, &manifest)
		if err != nil {
			return nil, addrBuildManifest{}, err
		}

	case err != nil:
		return nil, addrBuildManifest{}, err

	default:
		var ok bool
		manifest, ok = readAddrBuildManifest(stagingDir)
		if !ok {
			return nil, addrBuildManifest{}, fmt.Errorf(
				"address index build checkpoint is invalid")
		}
		if !addrBuildOnMainChain(chain, &manifest) {
			return nil, addrBuildManifest{}, fmt.Errorf(
				"address index build range is not on the " +
					"main chain")
		}
		stager, err = openAddrStager(stagingDir, &manifest, interrupt)
		if err != nil {
			return nil, addrBuildManifest{}, err
		}
	}

	startHeight, _ := addrBuildScanRange(
		manifest.Completed, targetHeight, chunkSize,
	)
	if startHeight > int64(targetHeight) {
		return stager, manifest, nil
	}

	numWorkers := min(runtime.GOMAXPROCS(0), addrBuildDecodedScanMaxWorkers)
	log.Infof("Scanning blocks %d to %d for address index entries "+
		"using %d workers", startHeight, targetHeight, numWorkers)
	totalBlocks := uint64(int64(targetHeight) - startHeight + 1)
	progress := newAddrScanProgress(totalBlocks)

	for manifest.Completed < targetHeight {
		chunkStart, chunkEnd := addrBuildScanRange(
			manifest.Completed, targetHeight, chunkSize,
		)
		err := idx.scanAddrHeightRange(chain, stager, chunkStart,
			chunkEnd, numWorkers, progress, interrupt)
		if err != nil {
			stager.close()
			return nil, addrBuildManifest{}, err
		}

		manifest.Completed = int32(chunkEnd)
		manifest.TargetHeight = targetHeight
		manifest.TargetHash = targetHash
		if err := stager.checkpoint(&manifest, interrupt); err != nil {
			stager.close()
			return nil, addrBuildManifest{}, err
		}
	}
	return stager, manifest, nil
}

// buildAddrIndexFromChain writes the address index for every block in the
// main chain.  The scan stages chunkSize blocks between checkpoints.
func (idx *AddrIndex) buildAddrIndexFromChain(
	chain *blockchain.BlockChain, chunkSize int64,
	interrupt <-chan struct{}) (chainhash.Hash, int32, error) {

	stager, manifest, err := idx.buildAddrIndexRecords(
		chain, chunkSize, interrupt,
	)
	if err != nil {
		return chainhash.Hash{}, 0, err
	}
	defer stager.close()

	blockIDs, err := idx.fetchAddrBlockIDs(
		chain, manifest.TargetHeight, interrupt,
	)
	if err != nil {
		return chainhash.Hash{}, 0, err
	}

	if interruptRequested(interrupt) {
		return chainhash.Hash{}, 0, errInterruptRequested
	}
	if err := markAddrBuildUnfinished(idx.db); err != nil {
		return chainhash.Hash{}, 0, err
	}

	log.Infof("Writing address index into the database")
	err = idx.writeAddrIndexToDB(
		stager, blockIDs, addrBuildWriteBatchBytes, interrupt,
	)
	if err != nil {
		return chainhash.Hash{}, 0, err
	}

	log.Infof("Built address index into the database at height %d (%s)",
		manifest.TargetHeight, manifest.TargetHash)
	return manifest.TargetHash, manifest.TargetHeight, nil
}

// fetchAddrBlockIDs loads the block IDs of the blocks through the target,
// indexed by height.
func (idx *AddrIndex) fetchAddrBlockIDs(chain *blockchain.BlockChain,
	targetHeight int32, interrupt <-chan struct{}) ([]uint32, error) {

	blockIDs := make([]uint32, int64(targetHeight)+1)
	err := idx.db.View(func(dbTx database.Tx) error {
		for i := range blockIDs {
			if interruptRequested(interrupt) {
				return errInterruptRequested
			}
			hash, err := chain.BlockHashByHeight(int32(i))
			if err != nil {
				return err
			}
			blockIDs[i], err = dbFetchBlockIDByHash(dbTx, hash)
			if err != nil {
				return err
			}
		}
		return nil
	})
	return blockIDs, err
}

// NeedsFastBuild reports whether the address index has a data directory to
// stage a fast build in, a database that can flush pending writes, and an
// uninitialized or unfinished address index.  Databases that do not implement
// Flush fall back to normal incremental catchup.
func (idx *AddrIndex) NeedsFastBuild(
	chain *blockchain.BlockChain) (bool, error) {

	if !idx.fastBuildEnabled() {
		return false, nil
	}

	var initialized bool
	err := idx.db.View(func(dbTx database.Tx) error {
		var fetchErr error
		initialized, fetchErr = dbAddrIndexInitialized(dbTx)
		return fetchErr
	})
	return err == nil && !initialized, err
}

// FastBuild builds an uninitialized address index from the main chain, as
// described at the top of this file, and sets the index tip.  The transaction
// index must be caught up before this method is called.
func (idx *AddrIndex) FastBuild(chain *blockchain.BlockChain,
	interrupt <-chan struct{}) (err error) {

	defer func() {
		if err == nil || errors.Is(err, errInterruptRequested) {
			return
		}

		log.Errorf("Address index fast build failed: %v", err)
		log.Errorf("Restart btcd with --addrindex to resume from " +
			"the last checkpoint. If restarting still fails, " +
			"run btcd with --dropaddrindex and then restart " +
			"with --addrindex to rebuild")
	}()

	needed, err := idx.NeedsFastBuild(chain)
	if err != nil || !needed {
		return err
	}

	log.Warnf("Older btcd versions cannot resume an interrupted " +
		"address index fast build and will fail to start until the " +
		"index is dropped with --dropaddrindex")

	builtHash, builtHeight, err := idx.buildAddrIndexFromChain(
		chain, addrBuildScanChunkSize, interrupt,
	)
	if err != nil {
		return err
	}

	err = idx.db.Update(func(dbTx database.Tx) error {
		return dbPutIndexerTip(
			dbTx, addrIndexKey, &builtHash, builtHeight,
		)
	})
	if err != nil {
		return err
	}

	// Keep staging until the completed index tip is durable on disk.
	if err := flushAddrIndexDB(idx.db); err != nil {
		return err
	}
	return removeAddrIndexBuildDir(idx.dataDir)
}

// addrIndexBuildDirExists returns the path of the build directory under
// dataDir and whether it exists.  An empty dataDir disables staging.
func addrIndexBuildDirExists(dataDir string) (string, bool, error) {
	if dataDir == "" {
		return "", false, nil
	}
	dir := filepath.Join(dataDir, addrIndexBuildDirName)
	_, err := os.Stat(dir)
	if err == nil {
		return dir, true, nil
	}
	if os.IsNotExist(err) {
		return dir, false, nil
	}
	return dir, false, err
}

// AddrIndexFastBuildDir returns the build directory and whether it exists.
func AddrIndexFastBuildDir(dataDir string) (string, bool) {
	dir, exists, _ := addrIndexBuildDirExists(dataDir)
	return dir, exists
}

// DropAddrIndexWithDataDir removes fast-build staging from dataDir (when
// configured) and drops the address index.  Because addrFastBuildMarker is
// flushed before any fast-build entries are written to the address index,
// removing staging before the database drop is crash-safe and requires no
// database Flush.  An empty dataDir drops only the database index.
func DropAddrIndexWithDataDir(db database.DB, dataDir string,
	interrupt <-chan struct{}) error {

	if interruptRequested(interrupt) {
		return errInterruptRequested
	}
	if dataDir != "" {
		if err := removeAddrIndexBuildDir(dataDir); err != nil {
			return err
		}
	}
	return DropAddrIndex(db, interrupt)
}
