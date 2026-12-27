// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
)

// BlockScripts has what a compact filter needs of a block in the main chain.
type BlockScripts struct {
	Hash, PrevHash chainhash.Hash

	// Outputs are the scripts of all outputs, and Spent those of the outputs
	// that the block spends, in order.
	Outputs, Spent [][]byte
}

// FetchBlockScripts returns the scripts of the block at a height. That is several
// times as fast as reading the block and its spend journal entry, because nothing
// else is decoded.
//
// This function is safe for concurrent access.
func (b *BlockChain) FetchBlockScripts(height int32) (*BlockScripts, error) {
	node := b.bestChain.NodeByHeight(height)
	if node == nil {
		return nil, errNotInMainChain(fmt.Sprintf("no block at height "+
			"%d exists", height))
	}

	var s *BlockScripts
	err := b.db.View(func(dbTx database.Tx) error {
		var err error
		s, err = DBFetchBlockScripts(dbTx, &node.hash)

		return err
	})

	return s, err
}

// DBFetchBlockScripts returns the scripts of a block of the main chain, for a tool
// that has the database without a BlockChain.
func DBFetchBlockScripts(dbTx database.Tx, hash *chainhash.Hash) (*BlockScripts,
	error) {

	raw, err := dbTx.FetchBlock(hash)
	if err != nil {
		return nil, err
	}
	outputs, inputs, err := scanBlockScripts(raw)
	if err != nil {
		return nil, fmt.Errorf("block %v: %w", hash, err)
	}
	s := &BlockScripts{Hash: *hash, Outputs: outputs}
	copy(s.PrevHash[:], raw[4:])

	// The decoded scripts don't use the memory of the database.
	journal, err := dbFetchSerializedSpent(dbTx, hash)
	if err != nil {
		return nil, err
	}
	s.Spent, err = decodeSpentScripts(journal, inputs)
	if err != nil {
		return nil, fmt.Errorf("block %v: %w", hash, err)
	}

	return s, nil
}

// DBFetchMainChain returns the hashes of all blocks of the main chain, from the
// genesis block on.
func DBFetchMainChain(dbTx database.Tx) ([]chainhash.Hash, error) {
	row := dbTx.Metadata().Get(chainStateKeyName)
	if row == nil {
		return nil, errors.New("the database has no chain")
	}
	best, err := deserializeBestChainState(row)
	if err != nil {
		return nil, err
	}
	hashes := make([]chainhash.Hash, best.height+1)
	for height := range hashes {
		hash, err := dbFetchHashByHeight(dbTx, int32(height))
		if err != nil {
			return nil, err
		}
		hashes[height] = *hash
	}
	if hashes[best.height] != best.hash {
		return nil, fmt.Errorf("block %v is not at height %d", best.hash,
			best.height)
	}

	return hashes, nil
}

// decodeSpentScripts returns the scripts of a spend journal entry with count
// outputs.
func decodeSpentScripts(serialized []byte, count int) ([][]byte, error) {
	// Each output has more than one byte. This is checked before memory is
	// allocated for them.
	if count > len(serialized) {
		return nil, errDeserialize(fmt.Sprintf("%d bytes in the spend "+
			"journal for %d outputs", len(serialized), count))
	}

	// The entry starts with the last output.
	scripts := make([][]byte, count)
	for i := count - 1; i >= 0; i-- {
		var stxo SpentTxOut
		n, err := decodeSpentTxOut(serialized, &stxo)
		if err != nil {
			return nil, err
		}
		serialized = serialized[n:]
		scripts[i] = stxo.PkScript
	}

	return scripts, nil
}

// scanBlockScripts returns the output scripts of a serialized block, and the number
// of inputs that are not of the coinbase. The scripts are part of raw. As in
// DBBlockFromBytes, bytes after the block are ignored.
func scanBlockScripts(raw []byte) ([][]byte, int, error) {
	s := scanner{rest: raw}
	s.skip(wire.MaxBlockHeaderPayload)
	numTxns := s.count(minTxSize)

	var (
		scripts = make([][]byte, 0, 2*numTxns)
		inputs  int
	)
	for i := uint64(0); i < numTxns && !s.failed; i++ {
		s.skip(4)
		numIn := s.count(minTxInSize)

		// A zero in place of the number of inputs is the marker of a
		// transaction with witnesses, and a flag follows.
		witness := numIn == 0
		if witness {
			s.skip(1)
			numIn = s.count(minTxInSize)
		}
		if i > 0 {
			inputs += int(numIn)
		}
		for j := uint64(0); j < numIn && !s.failed; j++ {
			s.skip(chainhash.HashSize + 4)
			s.bytes()
			s.skip(4)
		}

		numOut := s.count(minTxOutSize)
		for j := uint64(0); j < numOut && !s.failed; j++ {
			s.skip(8)
			scripts = append(scripts, s.bytes())
		}

		for j := uint64(0); witness && j < numIn && !s.failed; j++ {
			items := s.count(1)
			for k := uint64(0); k < items && !s.failed; k++ {
				s.bytes()
			}
		}
		s.skip(4)
	}
	if s.failed {
		return nil, 0, errDeserialize("unexpected end of the block")
	}

	return scripts, inputs, nil
}

const (
	// These are the smallest sizes of the parts of a block. They limit how many
	// there can be in the bytes that are left.
	minTxInSize  = chainhash.HashSize + 4 + 1 + 4
	minTxOutSize = 8 + 1
	minTxSize    = 4 + 1 + 1 + 4
)

// scanner reads from the front of rest. After a read past the end, failed is set and
// all others return nothing.
type scanner struct {
	rest   []byte
	failed bool
}

// skip returns the next n bytes.
func (s *scanner) skip(n uint64) []byte {
	if s.failed || n > uint64(len(s.rest)) {
		s.failed = true
		return nil
	}
	b := s.rest[:n:n]
	s.rest = s.rest[n:]

	return b
}

// varInt reads an integer in the variable length format.
func (s *scanner) varInt() uint64 {
	first := s.skip(1)
	if s.failed {
		return 0
	}
	if first[0] < 0xfd {
		return uint64(first[0])
	}
	var full [8]byte
	copy(full[:], s.skip(2<<(first[0]-0xfd)))

	return binary.LittleEndian.Uint64(full[:])
}

// bytes reads a length, and returns as many bytes.
func (s *scanner) bytes() []byte {
	return s.skip(s.varInt())
}

// count reads the number of parts that follow, which have at least size bytes each.
func (s *scanner) count(size int) uint64 {
	n := s.varInt()
	if n > uint64(len(s.rest)/size) {
		s.failed = true
		return 0
	}

	return n
}
