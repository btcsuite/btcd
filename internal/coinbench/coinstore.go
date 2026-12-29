// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinbench

import (
	"encoding/binary"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"sync"

	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// coinStore keeps coins in a coinstore.Store, and journals in a plain file.
type coinStore struct {
	dir string

	// durable is whether Flush waits for the disk. Without it, a crash loses
	// the newest blocks, which a node has in its block files and connects
	// again.
	durable bool

	store   *coinstore.Store
	journal *os.File
	height  int32
	hash    chainhash.Hash

	// locs has where Get found coins, since it can't return that.
	mu   sync.Mutex
	locs map[wire.OutPoint]coinstore.Loc
}

// OpenCoinStore opens a store whose Flush is durable.
func OpenCoinStore(dir string) (Store, error) { return openCoinStore(dir, true) }

// OpenCoinStoreReplay opens a store as a node would use it: the blocks in memory
// are not made durable, because the node can connect them again. This breaks the
// contract of Flush, and Close makes up for it.
func OpenCoinStoreReplay(dir string) (Store, error) {
	return openCoinStore(dir, false)
}

func openCoinStore(dir string, durable bool) (Store, error) {
	s := &coinStore{
		dir: filepath.Join(dir, "coins"), durable: durable,
		locs: make(map[wire.OutPoint]coinstore.Loc),
	}
	var err error
	s.journal, err = os.OpenFile(filepath.Join(dir, "journal"),
		os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	s.store, err = coinstore.Open(s.dir, coinstore.DefaultOptions())
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, errors.Join(err, s.journal.Close())
	}
	s.height, s.hash = s.store.Tip()

	return s, nil
}

func outpointOf(key []byte) wire.OutPoint {
	op := wire.OutPoint{Hash: chainhash.Hash(key[:32])}

	// The indexes of the benchmark are a single byte, below 128.
	op.Index = uint32(key[32])

	return op
}

func (s *coinStore) Load(rows iter.Seq2[[]byte, []byte]) error {
	l, err := coinstore.NewLoader(s.dir)
	if err != nil {
		return err
	}
	defer l.Abort()
	for key, value := range rows {
		op := outpointOf(key)
		if err := l.Add(&op, value); err != nil {
			return err
		}
	}
	if err := l.Finish(0, s.hash); err != nil {
		return err
	}
	s.store, err = coinstore.Open(s.dir, coinstore.DefaultOptions())

	return err
}

func (s *coinStore) Get(key []byte) ([]byte, error) {
	ops := [1]wire.OutPoint{outpointOf(key)}
	var coins [1]coinstore.Coin
	if err := s.store.Fetch(ops[:], coins[:]); err != nil {
		return nil, err
	}
	if coins[0].Found {
		s.mu.Lock()
		s.locs[ops[0]] = coins[0].Loc
		s.mu.Unlock()
	}

	return coins[0].Value, nil
}

func (s *coinStore) PutSpent(_ [32]byte, journal []byte) error {
	_, err := s.journal.Write(journal)

	return err
}

func (s *coinStore) Flush(puts []Row, deletes [][]byte) error {
	if s.store == nil {
		return s.journal.Sync()
	}
	b := &coinstore.Block{
		Height: s.height + 1, Prev: s.hash,
		Spends:  make([]coinstore.Spend, 0, len(deletes)),
		Creates: make([]coinstore.Create, 0, len(puts)),
	}
	binary.LittleEndian.PutUint32(b.Hash[:], uint32(b.Height))
	for _, key := range deletes {
		op := outpointOf(key)
		b.Spends = append(b.Spends, coinstore.Spend{
			Outpoint: op, Loc: s.locs[op],
		})
	}
	for _, row := range puts {
		b.Creates = append(b.Creates, coinstore.Create{
			Outpoint: outpointOf(row.Key), Value: row.Value,
		})
	}
	if err := s.store.Connect(b); err != nil {
		return err
	}
	s.height, s.hash = b.Height, b.Hash
	clear(s.locs)
	if !s.durable {
		return nil
	}

	return errors.Join(s.journal.Sync(), s.store.Flush())
}

func (s *coinStore) Close() error {
	err := s.journal.Close()
	if s.store == nil {
		return err
	}
	if !s.durable {
		err = errors.Join(err, s.store.Flush())
	}

	return errors.Join(err, s.store.Close())
}

// Stats describes the store, for the end of the benchmark.
func (s *coinStore) Stats() coinstore.Stats { return s.store.Stats() }
