// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/filterstore"
	"github.com/btcsuite/btcd/btcutil/v2/gcs/builder"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
)

// FilterCheck is the outcome of CheckFilterStore.
type FilterCheck struct {
	// Headers has the filter header at each height. Each one commits to all
	// filters up to there.
	Headers []chainhash.Hash

	// Bytes is the size of the filters, and Built the number of those that were
	// built again.
	Bytes int64
	Built int
}

// CheckFilterStore compares the filter store of a stopped node with its main chain.
// All filters are read, and the headers calculated. The filters of random blocks, or
// of all if there aren't more, are built again from the block and the spend journal.
func CheckFilterStore(db database.DB, dir string, blocks, workers int,
	seed uint64) (*FilterCheck, error) {

	var chain []chainhash.Hash
	err := db.View(func(dbTx database.Tx) error {
		var err error
		chain, err = blockchain.DBFetchMainChain(dbTx)

		return err
	})
	if err != nil {
		return nil, err
	}
	store, err := filterstore.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	if err := store.Check(chain, workers); err != nil {
		return nil, err
	}

	// All headers are right, so this changes nothing on disk.
	end, err := store.Settle(func(height int32) (chainhash.Hash, bool) {
		if int(height) >= len(chain) {
			return chainhash.Hash{}, false
		}

		return chain[height], true
	})
	if err != nil {
		return nil, err
	}
	if int(end) != len(chain) {
		return nil, AssertError(fmt.Sprintf("the store ends at %d, not %d",
			end, len(chain)))
	}
	sum := &FilterCheck{
		Headers: make([]chainhash.Hash, len(chain)), Bytes: store.Size(),
	}
	for height := range chain {
		e, err := store.Entry(int32(height), &chain[height])
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, AssertError("a settled filter is missing")
		}
		sum.Headers[height] = e.Header
	}

	var (
		rng     = rand.New(rand.NewPCG(seed, 0))
		heights = rng.Perm(len(chain))[:min(blocks, len(chain))]
		wg      sync.WaitGroup
		next    atomic.Int64
		errs    = make([]error, workers)
	)
	for w := range workers {
		wg.Go(func() {
			for errs[w] == nil {
				i := int(next.Add(1) - 1)
				if i >= len(heights) {
					return
				}
				height := heights[i]
				errs[w] = checkFilter(
					db, store, int32(height), &chain[height],
				)
			}
		})
	}
	wg.Wait()
	sum.Built = len(heights)

	return sum, errors.Join(errs...)
}

// checkFilter builds the filter of a block again, and compares it with the store.
func checkFilter(db database.DB, store *filterstore.Store, height int32,
	hash *chainhash.Hash) error {

	got, err := store.Filter(height, hash)
	if err != nil {
		return err
	}

	return db.View(func(dbTx database.Tx) error {
		s, err := blockchain.DBFetchBlockScripts(dbTx, hash)
		if err != nil {
			return err
		}
		f, err := builder.BuildBasicFilterFromScripts(
			hash, s.Outputs, s.Spent,
		)
		if err != nil {
			return err
		}
		want, err := f.NBytes()
		if err != nil {
			return err
		}
		if !bytes.Equal(want, got) {
			return fmt.Errorf("the filter of block %v at height %d is "+
				"wrong", hash, height)
		}

		return nil
	})
}
