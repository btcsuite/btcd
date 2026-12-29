// Copyright (c) 2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/gcs"
	"github.com/btcsuite/btcd/btcutil/v2/gcs/builder"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// cfIndexName is the human-readable name for the index.
	cfIndexName = "committed filter index"
)

// Committed filters come in one flavor currently: basic. They are generated
// and dropped in pairs, and both are indexed by a block's hash.  Besides
// holding different content, they also live in different buckets.
var (
	// cfIndexParentBucketKey is the name of the parent bucket used to
	// house the index. The rest of the buckets live below this bucket.
	cfIndexParentBucketKey = []byte("cfindexparentbucket")

	// cfIndexKeys is an array of db bucket names used to house indexes of
	// block hashes to cfilters.
	cfIndexKeys = [][]byte{
		[]byte("cf0byhashidx"),
	}

	// cfHeaderKeys is an array of db bucket names used to house indexes of
	// block hashes to cf headers.
	cfHeaderKeys = [][]byte{
		[]byte("cf0headerbyhashidx"),
	}

	// cfHashKeys is an array of db bucket names used to house indexes of
	// block hashes to cf hashes.
	cfHashKeys = [][]byte{
		[]byte("cf0hashbyhashidx"),
	}

	maxFilterType = uint8(len(cfHeaderKeys) - 1)

	// zeroHash is the chainhash.Hash value of all zero bytes, defined here
	// for convenience.
	zeroHash chainhash.Hash
)

// dbFetchFilterIdxEntry retrieves a data blob from the filter index database.
// An entry's absence is not considered an error.
func dbFetchFilterIdxEntry(dbTx database.Tx, key []byte, h *chainhash.Hash) ([]byte, error) {
	idx := dbTx.Metadata().Bucket(cfIndexParentBucketKey).Bucket(key)
	return idx.Get(h[:]), nil
}

// dbStoreFilterIdxEntry stores a data blob in the filter index database.
func dbStoreFilterIdxEntry(dbTx database.Tx, key []byte, h *chainhash.Hash, f []byte) error {
	idx := dbTx.Metadata().Bucket(cfIndexParentBucketKey).Bucket(key)
	return idx.Put(h[:], f)
}

// dbDeleteFilterIdxEntry deletes a data blob from the filter index database.
func dbDeleteFilterIdxEntry(dbTx database.Tx, key []byte, h *chainhash.Hash) error {
	idx := dbTx.Metadata().Bucket(cfIndexParentBucketKey).Bucket(key)
	return idx.Delete(h[:])
}

// CfIndex implements a committed filter (cf) by hash index.
type CfIndex struct {
	db          database.DB
	chainParams *chaincfg.Params

	// batch is the number of blocks that catchUp stores in one transaction.
	batch int32

	// store has the filters instead of the database, unless it is nil.
	store *FilterIndex
}

// cfPart is one of the things that are stored for each block.
type cfPart int

const (
	cfFilter cfPart = iota
	cfHeader
	cfHash
)

// keys returns the names of the buckets, by the type of the filter.
func (p cfPart) keys() [][]byte {
	return [...][][]byte{cfIndexKeys, cfHeaderKeys, cfHashKeys}[p]
}

// Ensure the CfIndex type implements the Indexer interface.
var _ Indexer = (*CfIndex)(nil)

// Ensure the CfIndex type implements the NeedsInputser interface.
var _ NeedsInputser = (*CfIndex)(nil)

// Ensure the CfIndex type implements the blockchain.HandoffIndex interface.
var _ blockchain.HandoffIndex = (*CfIndex)(nil)

// NeedsInputs signals that the index requires the referenced inputs in order
// to properly create the index.
//
// This implements the NeedsInputser interface.
func (idx *CfIndex) NeedsInputs() bool {
	return true
}

// Init initializes the hash-based cf index. This is part of the Indexer
// interface.
func (idx *CfIndex) Init() error {
	return nil // Nothing to do.
}

// Key returns the database key to use for the index as a byte slice. This is
// part of the Indexer interface.
func (idx *CfIndex) Key() []byte {
	return cfIndexParentBucketKey
}

// Name returns the human-readable name of the index. This is part of the
// Indexer interface.
func (idx *CfIndex) Name() string {
	return cfIndexName
}

// Create is invoked when the indexer manager determines the index needs to
// be created for the first time. It creates buckets for the two hash-based cf
// indexes (regular only currently).
func (idx *CfIndex) Create(dbTx database.Tx) error {
	meta := dbTx.Metadata()

	cfIndexParentBucket, err := meta.CreateBucket(cfIndexParentBucketKey)
	if err != nil {
		return err
	}

	for _, bucketName := range cfIndexKeys {
		_, err = cfIndexParentBucket.CreateBucket(bucketName)
		if err != nil {
			return err
		}
	}

	for _, bucketName := range cfHeaderKeys {
		_, err = cfIndexParentBucket.CreateBucket(bucketName)
		if err != nil {
			return err
		}
	}

	for _, bucketName := range cfHashKeys {
		_, err = cfIndexParentBucket.CreateBucket(bucketName)
		if err != nil {
			return err
		}
	}

	return nil
}

// storeFilter stores a given filter, and performs the steps needed to
// generate the filter's header.
func storeFilter(dbTx database.Tx, block *btcutil.Block, f *gcs.Filter,
	filterType wire.FilterType) error {
	if uint8(filterType) > maxFilterType {
		return errors.New("unsupported filter type")
	}

	// Figure out which buckets to use.
	fkey := cfIndexKeys[filterType]
	hkey := cfHeaderKeys[filterType]
	hashkey := cfHashKeys[filterType]

	// Start by storing the filter.
	h := block.Hash()
	filterBytes, err := f.NBytes()
	if err != nil {
		return err
	}
	err = dbStoreFilterIdxEntry(dbTx, fkey, h, filterBytes)
	if err != nil {
		return err
	}

	// Next store the filter hash.
	filterHash, err := builder.GetFilterHash(f)
	if err != nil {
		return err
	}
	err = dbStoreFilterIdxEntry(dbTx, hashkey, h, filterHash[:])
	if err != nil {
		return err
	}

	// Then fetch the previous block's filter header.
	var prevHeader *chainhash.Hash
	ph := &block.MsgBlock().Header.PrevBlock
	if ph.IsEqual(&zeroHash) {
		prevHeader = &zeroHash
	} else {
		pfh, err := dbFetchFilterIdxEntry(dbTx, hkey, ph)
		if err != nil {
			return err
		}

		// Construct the new block's filter header, and store it.
		prevHeader, err = chainhash.NewHash(pfh)
		if err != nil {
			return err
		}
	}

	fh, err := builder.MakeHeaderForFilter(f, *prevHeader)
	if err != nil {
		return err
	}
	return dbStoreFilterIdxEntry(dbTx, hkey, h, fh[:])
}

// ConnectBlock is invoked by the index manager when a new block has been
// connected to the main chain. This indexer adds a hash-to-cf mapping for
// every passed block. This is part of the Indexer interface.
func (idx *CfIndex) ConnectBlock(dbTx database.Tx, block *btcutil.Block,
	stxos []blockchain.SpentTxOut) error {

	f, err := buildFilter(block, stxos)
	if err != nil {
		return err
	}

	return storeFilter(dbTx, block, f, wire.GCSFilterRegular)
}

// buildFilter returns the basic filter of a block, given the outputs that it
// spends.
func buildFilter(block *btcutil.Block,
	stxos []blockchain.SpentTxOut) (*gcs.Filter, error) {

	prevScripts := make([][]byte, len(stxos))
	for i, stxo := range stxos {
		prevScripts[i] = stxo.PkScript
	}

	return builder.BuildBasicFilter(block.MsgBlock(), prevScripts)
}

// PrepareHandoff creates the index if it doesn't exist.  It has the genesis block
// at most, since the chain has no others.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *CfIndex) PrepareHandoff(dbTx database.Tx) error {
	tips, err := dbTx.Metadata().CreateBucketIfNotExists(indexTipsBucketName)
	if err != nil {
		return err
	}
	if tips.Get(indexDropKey(cfIndexParentBucketKey)) != nil {
		return fmt.Errorf("the %s is being dropped", cfIndexName)
	}
	if tips.Get(cfIndexParentBucketKey) == nil {
		if err := idx.Create(dbTx); err != nil {
			return err
		}

		return dbPutIndexerTip(
			dbTx, cfIndexParentBucketKey, &chainhash.Hash{}, -1,
		)
	}
	_, height, err := dbFetchIndexerTip(dbTx, cfIndexParentBucketKey)
	if err == nil && height > 0 {
		err = fmt.Errorf("the %s is at height %d already", cfIndexName,
			height)
	}

	return err
}

// HandoffBlock returns a function that stores the filter of a block and its hash.
// The headers need those of all blocks before, and are left to FinishHandoff.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *CfIndex) HandoffBlock(block *btcutil.Block,
	stxos []blockchain.SpentTxOut) (func(database.Tx) error, int, error) {

	f, err := buildFilter(block, stxos)
	if err != nil {
		return nil, 0, err
	}
	filter, err := f.NBytes()
	if err != nil {
		return nil, 0, err
	}
	filterHash, err := builder.GetFilterHash(f)
	if err != nil {
		return nil, 0, err
	}
	hash := *block.Hash()
	store := func(dbTx database.Tx) error {
		err := dbStoreFilterIdxEntry(
			dbTx, cfIndexKeys[wire.GCSFilterRegular], &hash, filter,
		)
		if err != nil {
			return err
		}

		return dbStoreFilterIdxEntry(
			dbTx, cfHashKeys[wire.GCSFilterRegular], &hash,
			filterHash[:],
		)
	}

	return store, len(filter) + len(filterHash), nil
}

// HasHandoffBlock returns whether the filter of a block is stored.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *CfIndex) HasHandoffBlock(dbTx database.Tx, hash *chainhash.Hash) bool {
	filterHash, err := dbFetchFilterIdxEntry(
		dbTx, cfHashKeys[wire.GCSFilterRegular], hash,
	)

	return err == nil && filterHash != nil
}

// FinishHandoff stores the filter headers, and moves the index to the last block
// before the first one without a filter, whose height it returns.
//
// This is part of the blockchain.HandoffIndex interface.
func (idx *CfIndex) FinishHandoff(dbTx database.Tx,
	blocks []chainhash.Hash) (int32, error) {

	genesis := btcutil.NewBlock(idx.chainParams.GenesisBlock)
	if err := idx.ConnectBlock(dbTx, genesis, nil); err != nil {
		return 0, err
	}
	parent := dbTx.Metadata().Bucket(cfIndexParentBucketKey)
	hashes := parent.Bucket(cfHashKeys[wire.GCSFilterRegular])
	headers := parent.Bucket(cfHeaderKeys[wire.GCSFilterRegular])
	header, err := chainhash.NewHash(headers.Get(genesis.Hash()[:]))
	if err != nil {
		return 0, err
	}

	last := 0
	var both [2 * chainhash.HashSize]byte
	for i := 1; i < len(blocks); i++ {
		filterHash := hashes.Get(blocks[i][:])
		if filterHash == nil {
			break
		}

		// See builder.MakeHeaderForFilter.
		copy(both[:], filterHash)
		copy(both[chainhash.HashSize:], header[:])
		next := chainhash.DoubleHashH(both[:])

		// The transaction keeps the slice, so each header has its own.
		if err := headers.Put(blocks[i][:], next[:]); err != nil {
			return 0, err
		}
		header, last = &next, i
	}

	return int32(last), dbPutIndexerTip(
		dbTx, cfIndexParentBucketKey, &blocks[last], int32(last),
	)
}

// DisconnectBlock is invoked by the index manager when a block has been
// disconnected from the main chain.  This indexer removes the hash-to-cf
// mapping for every passed block. This is part of the Indexer interface.
func (idx *CfIndex) DisconnectBlock(dbTx database.Tx, block *btcutil.Block,
	_ []blockchain.SpentTxOut) error {

	for _, key := range cfIndexKeys {
		err := dbDeleteFilterIdxEntry(dbTx, key, block.Hash())
		if err != nil {
			return err
		}
	}

	for _, key := range cfHeaderKeys {
		err := dbDeleteFilterIdxEntry(dbTx, key, block.Hash())
		if err != nil {
			return err
		}
	}

	for _, key := range cfHashKeys {
		err := dbDeleteFilterIdxEntry(dbTx, key, block.Hash())
		if err != nil {
			return err
		}
	}

	return nil
}

// entryByBlockHash fetches a filter index entry of a particular type
// (eg. filter, filter header, etc) for a filter type and block hash.
func (idx *CfIndex) entryByBlockHash(part cfPart,
	filterType wire.FilterType, h *chainhash.Hash) ([]byte, error) {

	if uint8(filterType) > maxFilterType {
		return nil, errors.New("unsupported filter type")
	}
	if idx.store != nil {
		entries, err := idx.store.lookup(part, []*chainhash.Hash{h})
		if err != nil {
			return nil, err
		}

		return entries[0], nil
	}
	key := part.keys()[filterType]

	var entry []byte
	err := idx.db.View(func(dbTx database.Tx) error {
		var err error
		entry, err = dbFetchFilterIdxEntry(dbTx, key, h)
		return err
	})
	return entry, err
}

// entriesByBlockHashes batch fetches a filter index entry of a particular type
// (eg. filter, filter header, etc) for a filter type and slice of block hashes.
func (idx *CfIndex) entriesByBlockHashes(part cfPart,
	filterType wire.FilterType, blockHashes []*chainhash.Hash) ([][]byte, error) {

	if uint8(filterType) > maxFilterType {
		return nil, errors.New("unsupported filter type")
	}
	if idx.store != nil {
		return idx.store.lookup(part, blockHashes)
	}
	key := part.keys()[filterType]

	entries := make([][]byte, 0, len(blockHashes))
	err := idx.db.View(func(dbTx database.Tx) error {
		for _, blockHash := range blockHashes {
			entry, err := dbFetchFilterIdxEntry(dbTx, key, blockHash)
			if err != nil {
				return err
			}
			entries = append(entries, entry)
		}
		return nil
	})
	return entries, err
}

// FilterByBlockHash returns the serialized contents of a block's basic or
// committed filter.
func (idx *CfIndex) FilterByBlockHash(h *chainhash.Hash,
	filterType wire.FilterType) ([]byte, error) {
	return idx.entryByBlockHash(cfFilter, filterType, h)
}

// FiltersByBlockHashes returns the serialized contents of a block's basic or
// committed filter for a set of blocks by hash.
func (idx *CfIndex) FiltersByBlockHashes(blockHashes []*chainhash.Hash,
	filterType wire.FilterType) ([][]byte, error) {
	return idx.entriesByBlockHashes(cfFilter, filterType, blockHashes)
}

// FilterHeaderByBlockHash returns the serialized contents of a block's basic
// committed filter header.
func (idx *CfIndex) FilterHeaderByBlockHash(h *chainhash.Hash,
	filterType wire.FilterType) ([]byte, error) {
	return idx.entryByBlockHash(cfHeader, filterType, h)
}

// FilterHeadersByBlockHashes returns the serialized contents of a block's
// basic committed filter header for a set of blocks by hash.
func (idx *CfIndex) FilterHeadersByBlockHashes(blockHashes []*chainhash.Hash,
	filterType wire.FilterType) ([][]byte, error) {
	return idx.entriesByBlockHashes(cfHeader, filterType, blockHashes)
}

// FilterHashByBlockHash returns the serialized contents of a block's basic
// committed filter hash.
func (idx *CfIndex) FilterHashByBlockHash(h *chainhash.Hash,
	filterType wire.FilterType) ([]byte, error) {
	return idx.entryByBlockHash(cfHash, filterType, h)
}

// FilterHashesByBlockHashes returns the serialized contents of a block's basic
// committed filter hash for a set of blocks by hash.
func (idx *CfIndex) FilterHashesByBlockHashes(blockHashes []*chainhash.Hash,
	filterType wire.FilterType) ([][]byte, error) {
	return idx.entriesByBlockHashes(cfHash, filterType, blockHashes)
}

// NewCfIndex returns a new instance of an indexer that is used to create a
// mapping of the hashes of all blocks in the blockchain to their respective
// committed filters.
//
// It implements the Indexer interface which plugs into the IndexManager that
// in turn is used by the blockchain package. This allows the index to be
// seamlessly maintained along with the chain.
func NewCfIndex(db database.DB, chainParams *chaincfg.Params) *CfIndex {
	return &CfIndex{
		db: db, chainParams: chainParams, batch: catchUpBatch,
	}
}

// DropCfIndex drops the CF index from the provided database if exists.
func DropCfIndex(db database.DB, interrupt <-chan struct{}) error {
	return dropIndex(db, cfIndexParentBucketKey, cfIndexName, interrupt)
}

// CfIndexInitialized returns true if the cfindex has been created previously.
func CfIndexInitialized(db database.DB) bool {
	var exists bool
	db.View(func(dbTx database.Tx) error {
		bucket := dbTx.Metadata().Bucket(cfIndexParentBucketKey)
		exists = bucket != nil
		return nil
	})

	return exists
}
