// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"bytes"
	"context"
	"errors"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// ChainStore is a BlockStore that writes into the database of a chain, so that
// the chain can take over when the pipeline is done. See blockchain.Handoff.
type ChainStore struct {
	chain   *blockchain.BlockChain
	handoff *blockchain.Handoff
	archive BlockStore
}

// These can take the place of an Archive.
var (
	_ BlockStore = (*ChainStore)(nil)
	_ BlockStore = (*Archive)(nil)
	_ BlockStore = (*BitcoindBlocks)(nil)
)

// NewChainStore returns the store for a sync of the chain to height tip. Blocks
// that are in the archive are copied from there. The archive is not changed, and
// is not needed after Finish, once the database of the chain is closed.
func NewChainStore(chain *blockchain.BlockChain, tip int32,
	archive BlockStore, cfg blockchain.HandoffConfig) (*ChainStore, error) {

	handoff, err := chain.NewHandoff(tip, cfg)
	if err != nil {
		return nil, err
	}

	return &ChainStore{chain, handoff, archive}, nil
}

// Has implements BlockStore. A database error counts as a missing block, and
// comes up again when the block is put.
func (s *ChainStore) Has(height int32, hash *chainhash.Hash) bool {
	if s.archive.Has(height, hash) {
		return true
	}
	has, err := s.handoff.HasBlock(hash)

	return err == nil && has
}

// Put implements BlockStore.
func (s *ChainStore) Put(_ int32, raw []byte) error {
	// The database needs only the hash and the bytes.
	var header wire.BlockHeader
	if err := header.Deserialize(bytes.NewReader(raw)); err != nil {
		return err
	}

	return s.handoff.StoreBlock(btcutil.NewBlockFromBlockAndBytes(
		&wire.MsgBlock{Header: header}, raw,
	), true)
}

// Get implements BlockStore.
func (s *ChainStore) Get(height int32) ([]byte, error) {
	hash, err := s.chain.HeaderHashByHeight(height)
	if err != nil {
		return nil, err
	}
	if s.archive.Has(height, hash) {
		return s.archive.Get(height)
	}

	return s.handoff.FetchBlock(hash)
}

// Verified is a callback for Config.
func (s *ChainStore) Verified(block *btcutil.Block,
	spent []blockchain.SpentTxOut) error {

	// A block of the archive is copied now, while it is in memory.
	if s.archive.Has(block.Height(), block.Hash()) {
		if err := s.handoff.StoreBlock(block, false); err != nil {
			return err
		}
	}

	return s.handoff.PutSpent(block, spent)
}

// Restored is a callback for Config.
func (s *ChainStore) Restored(height int32, txs uint32) error {
	return s.handoff.Restore(height, txs)
}

// Release is a callback for Config that prunes the database. It needs a target in
// the configuration of the handoff.
func (s *ChainStore) Release(done func(height int32) bool) error {
	return s.handoff.Prune(done)
}

// Sync implements BlockStore. It also makes the outputs durable that Verified has
// stored.
func (s *ChainStore) Sync() error {
	return errors.Join(s.archive.Sync(), s.handoff.Sync())
}

// Joined returns a callback for Config that writes the UTXO set while the blocks
// are still being checked. It holds about memory bytes of coins at a time.
func (s *ChainStore) Joined(workers int,
	memory int64) func(context.Context, *coindelta.Delta) error {

	return func(ctx context.Context, utxos *coindelta.Delta) error {
		return s.handoff.LoadCoins(ctx, utxos, workers, memory)
	}
}

// Finish moves the chain to the tip. The pipeline must have succeeded with both
// callbacks.
func (s *ChainStore) Finish() error { return s.handoff.Commit() }

// Abort gives up the sync, or does nothing after Finish. See blockchain.Handoff.
func (s *ChainStore) Abort() error { return s.handoff.Abort() }
