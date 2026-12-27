// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/btcsuite/btcd/blockchain/indexstore"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
)

// StoreCheck is the outcome of CheckStore. The times are those of single lookups,
// and include reading the transaction.
type StoreCheck struct {
	Stats indexstore.Stats

	// Blocks, Txs and Addrs are the numbers of samples.
	Blocks, Txs, Addrs int

	// TxTimes has the first lookup of each transaction, and TxAgain the
	// second one. AddrTimes has the lookups of the newest 100 transactions of
	// an address.
	TxTimes, TxAgain, AddrTimes []time.Duration
}

// checker checks samples of a store.
type checker struct {
	store  *indexstore.Store
	snap   *indexstore.Snapshot
	params *chaincfg.Params
	addrs  int
	StoreCheck
}

// CheckStore compares the index store of a stopped node with random blocks. It looks
// up every transaction of these blocks. For some of the transactions, it also
// checks that all addresses in the outputs and in the spent outputs lead to them.
func CheckStore(db database.DB, params *chaincfg.Params, dir string, blocks,
	addrs, workers int, seed uint64) (*StoreCheck, error) {

	// No merge starts, so the files stay as they are.
	opts := indexstore.DefaultOptions()
	opts.Policy.Merges = 0
	store, err := indexstore.Open(dir, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	end := store.End()
	if end == 0 {
		return nil, errors.New("the index store is empty")
	}
	snap, err := store.Snapshot()
	if err != nil {
		return nil, err
	}
	defer snap.Release()

	var (
		wg   sync.WaitGroup
		jobs = make(chan int32)
		errs = make([]error, workers)
		all  = make([]*checker, workers)
	)
	for w := range workers {
		c := &checker{store: store, snap: snap, params: params, addrs: addrs}
		all[w] = c
		rng := rand.New(rand.NewPCG(seed, uint64(w)))
		wg.Go(func() {
			for height := range jobs {
				if errs[w] != nil {
					continue
				}
				err := db.View(func(dbTx database.Tx) error {
					return c.block(dbTx, height, rng)
				})
				if err != nil {
					errs[w] = fmt.Errorf("block %d: %w",
						height, err)
				}
			}
		})
	}
	rng := rand.New(rand.NewPCG(seed, math.MaxUint64))
	for range blocks {
		jobs <- rng.Int32N(end)
	}
	close(jobs)
	wg.Wait()

	sum := &StoreCheck{Stats: store.Stats()}
	for _, c := range all {
		sum.Blocks += c.Blocks
		sum.Txs += c.Txs
		sum.Addrs += c.Addrs
		sum.TxTimes = append(sum.TxTimes, c.TxTimes...)
		sum.TxAgain = append(sum.TxAgain, c.TxAgain...)
		sum.AddrTimes = append(sum.AddrTimes, c.AddrTimes...)
	}
	for _, times := range [][]time.Duration{
		sum.TxTimes, sum.TxAgain, sum.AddrTimes,
	} {
		slices.Sort(times)
	}

	return sum, errors.Join(errs...)
}

// block checks one block.
func (c *checker) block(dbTx database.Tx, height int32, rng *rand.Rand) error {
	hash, ok, err := c.store.BlockHash(height)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the index has no hash")
	}
	raw, err := dbTx.FetchBlock(&hash)
	if err != nil {
		return err
	}
	block, err := btcutil.NewBlockFromBytes(raw)
	if err != nil {
		return err
	}
	starts, err := indexstore.TxStarts(raw)
	if err != nil {
		return err
	}
	c.Blocks++
	fetch := fetcher(dbTx)

	// Two old coinbase transactions are in two blocks. The newer ones count.
	for _, i := range rng.Perm(len(starts)) {
		id := block.Transactions()[i].Hash()
		for again := range 2 {
			start := time.Now()
			at, _, err := c.snap.Tx(id, fetch)
			took := time.Since(start)
			if err != nil {
				return err
			}
			here := at.Height == height && at.Off == starts[i]
			if !here && (i != 0 || at.Height <= height) {

				return fmt.Errorf("transaction %v is found at %v",
					id, at)
			}
			if again == 0 {
				c.TxTimes = append(c.TxTimes, took)
			} else {
				c.TxAgain = append(c.TxAgain, took)
			}
		}
		c.Txs++
	}

	var unknown chainhash.Hash
	for i := range unknown {
		unknown[i] = byte(rng.Uint32())
	}
	at, found, err := c.snap.Tx(&unknown, fetch)
	if err != nil {
		return err
	}
	if found != nil {
		return fmt.Errorf("an unknown transaction is found at %v", at)
	}
	if !c.store.Addrs() {
		return nil
	}

	for _, i := range rng.Perm(len(starts))[:min(len(starts), c.addrs)] {
		tx := block.Transactions()[i].MsgTx()
		scripts := make([][]byte, 0, len(tx.TxOut)+len(tx.TxIn))
		for _, out := range tx.TxOut {
			scripts = append(scripts, out.PkScript)
		}
		for _, in := range tx.TxIn {
			if i == 0 || len(scripts) > 100 {
				break
			}
			op := &in.PreviousOutPoint
			_, rawPrev, err := c.snap.Tx(&op.Hash, fetch)
			if err != nil {
				return err
			}
			if rawPrev == nil {
				return fmt.Errorf("the spent transaction %v is "+
					"missing", op.Hash)
			}
			prev, err := btcutil.NewTxFromBytes(rawPrev)
			if err != nil {
				return err
			}
			if int(op.Index) >= len(prev.MsgTx().TxOut) {
				return fmt.Errorf("there is no output %v", op)
			}
			scripts = append(scripts,
				prev.MsgTx().TxOut[op.Index].PkScript)
		}
		for _, script := range scripts {
			if err := c.script(script, height, starts[i],
				fetch); err != nil {

				return fmt.Errorf("transaction %v, script %x: %w",
					block.Transactions()[i].Hash(), script,
					err)
			}
		}
	}

	return nil
}

// script checks that all addresses of a script lead to a transaction.
func (c *checker) script(script []byte, height int32, off uint32,
	fetch indexstore.Fetch) error {

	var hashes []indexstore.AddrHash
	addrNames(script, c.params, func(name []byte) {
		hashes = append(hashes, c.store.Salt().AddrHash(name))
	})
	for _, hash := range hashes {
		start := time.Now()
		txs, _, err := c.snap.AddrTxs(hash, 0, 100, true)
		if err != nil {
			return err
		}
		for i := range txs {
			if _, _, err := txs[i].Resolve(fetch); err != nil {
				return err
			}
		}
		c.AddrTimes = append(c.AddrTimes, time.Since(start))
		c.Addrs++

		// The list may be long, so this searches in it.
		_, count, err := c.snap.AddrTxs(hash, math.MaxInt32, 0, false)
		if err != nil {
			return err
		}
		var failed error
		at := func(i int) indexstore.Region {
			txs, _, err := c.snap.AddrTxs(hash, i, 1, false)
			if err == nil && len(txs) != 1 {
				err = fmt.Errorf("entry %d of %d is missing", i,
					count)
			}
			if err != nil {
				failed = err
				return indexstore.Region{}
			}
			region, _, err := txs[0].Resolve(fetch)
			if err != nil {
				failed = err
			}

			return region
		}
		i := sort.Search(count, func(i int) bool {
			r := at(i)
			return r.Height > height || r.Height == height &&
				r.Off >= off
		})
		if failed == nil && i < count {
			if r := at(i); r.Height == height && r.Off == off {
				continue
			}
		}
		if failed != nil {
			return failed
		}

		return fmt.Errorf("it is missing in the list of %d", count)
	}

	return nil
}
