// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Command coinsum computes what gettxoutsetinfo muhash of Bitcoin Core reports,
// from the coins that a stopped btcd node has on disk.
//
//	coinsum ~/.btcd/data/mainnet
//
// btcd doesn't store an output whose script can't be parsed, since nobody can ever
// spend it. Bitcoin Core does. So after the line about the coins on disk, there is
// one with "as Bitcoin Core counts", which includes these outputs. The tool finds
// them in the blocks of the node, all of which it reads. With -blocks=false, it
// doesn't, and only prints the first line. That is all it can do for a pruned node.
//
// The argument is the directory that holds blocks_ffldb. If there is a coin store
// next to it, in the directory coins, the tool reports on that too, before the
// database. A node only keeps the one that it uses up to date.
//
// The coins may belong to an older block than the best one of the node, which
// then connects the blocks between them at its next start. The height and the hash
// in the output are those of the coins. So Bitcoin Core has to be asked for the
// same height:
//
//	bitcoin-cli gettxoutsetinfo muhash HEIGHT
//
// Nothing in the directory is changed. The node can't start while the tool is
// running.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/blockchain/deltasync"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	databaseDir  = "blocks_ffldb"
	coinStoreDir = "coins"

	// progressStep is the number of coins between two progress messages.
	progressStep = 10_000_000

	// blockStep is the number of blocks between two progress messages.
	blockStep = 50_000
)

// numParts is the number of separate sums. It is much larger than the number of
// goroutines, so that they rarely want the same one.
const numParts = 256

// summer adds up coins that many goroutines pass to add.
type summer struct {
	// height is that of the block that the coins should belong to.
	height int32
	count  atomic.Int64
	start  time.Time
	parts  [numParts]part
}

type part struct {
	mu            sync.Mutex
	coins, amount int64
	hash          *deltasync.MuHash
}

func newSummer(height int32) *summer {
	s := &summer{height: height, start: time.Now()}
	for i := range s.parts {
		s.parts[i].hash = deltasync.NewMuHash()
	}

	return s
}

// addEntry adds a coin from the disk.
func (s *summer) addEntry(op *wire.OutPoint, entry *blockchain.UtxoEntry) error {
	coin := coindelta.Coin{
		Value: entry.Amount(), Height: entry.BlockHeight(),
		CoinBase: entry.IsCoinBase(), PkScript: entry.PkScript(),
	}
	if coin.Height > s.height {
		return fmt.Errorf("coin %v is from height %d, but the coins "+
			"should be those at height %d", op, coin.Height, s.height)
	}

	s.add(op, &coin)
	if n := s.count.Add(1); n%progressStep == 0 {
		log.Printf("%d million coins read after %v", n/1_000_000,
			time.Since(s.start).Round(time.Second))
	}

	return nil
}

func (s *summer) add(op *wire.OutPoint, coin *coindelta.Coin) {
	// Any free part will do.
	i := int(op.Hash[1])
	for !s.parts[i].mu.TryLock() {
		i = (i + 1) % numParts
	}
	p := &s.parts[i]
	p.coins++
	p.amount += coin.Value
	p.hash.Add(*op, coin)
	p.mu.Unlock()
}

// leftOut returns whether btcd doesn't store an output that Bitcoin Core does.
func leftOut(script []byte) bool {
	return txscript.IsUnspendable(script) && script[0] != txscript.OP_RETURN &&
		len(script) <= txscript.MaxScriptSize
}

// addLeftOut adds the outputs up to the height that btcd doesn't store, and
// returns their number. None of them is ever spent.
func (s *summer) addLeftOut(meta *ffldb.Metadata, workers int) (int64, error) {
	var (
		wg    sync.WaitGroup
		next  atomic.Int32
		found atomic.Int64
		stop  atomic.Bool
		errs  = make([]error, workers)
		start = time.Now()
	)
	for i := range workers {
		wg.Go(func() {
			for !stop.Load() {
				// The outputs of the genesis block aren't coins.
				height := next.Add(1)
				if height > s.height {
					return
				}
				n, err := s.addLeftOutAt(meta, height)
				if err != nil {
					errs[i] = err
					stop.Store(true)
				}
				found.Add(n)
				if height%blockStep == 0 {
					log.Printf("height %d read after %v", height,
						time.Since(start).Round(time.Second))
				}
			}
		})
	}
	wg.Wait()

	return found.Load(), errors.Join(errs...)
}

func (s *summer) addLeftOutAt(meta *ffldb.Metadata, height int32) (int64, error) {
	hash, err := blockchain.SavedBlockHash(meta, height)
	if err != nil {
		return 0, err
	}
	raw, err := meta.ReadBlock(&hash)
	if err != nil {
		return 0, err
	}
	var block wire.MsgBlock
	if err := block.Deserialize(bytes.NewReader(raw)); err != nil {
		return 0, fmt.Errorf("block %v: %w", hash, err)
	}
	if block.BlockHash() != hash {
		return 0, fmt.Errorf("block %v is another one on disk", hash)
	}
	found := int64(0)
	for i, tx := range block.Transactions {
		var id *chainhash.Hash
		for j, out := range tx.TxOut {
			if !leftOut(out.PkScript) {
				continue
			}
			if id == nil {
				h := tx.TxHash()
				id = &h
			}
			found++
			s.add(&wire.OutPoint{Hash: *id, Index: uint32(j)},
				&coindelta.Coin{
					Value: out.Value, Height: height,
					CoinBase: i == 0, PkScript: out.PkScript,
				})
		}
	}

	return found, nil
}

// sum returns the result once all calls of add have returned.
func (s *summer) sum() deltasync.Summary {
	var (
		sum  deltasync.Summary
		hash = deltasync.NewMuHash()
	)
	for i := range s.parts {
		p := &s.parts[i]
		sum.Coins += p.coins
		sum.Amount += p.amount
		hash.Combine(p.hash)
	}
	sum.MuHash = hash.Sum()

	return sum
}

// reporter prints the results.
type reporter struct {
	out     io.Writer
	meta    *ffldb.Metadata
	workers int

	// blocks is whether to look for the outputs that btcd doesn't store.
	blocks bool
}

func (r *reporter) print(name string, block *chainhash.Hash, s *summer) error {
	sum := s.sum()
	const coin = 100_000_000
	_, err := fmt.Fprintf(r.out, "%s: height %d, block %v, txouts %d, "+
		"total_amount %d.%08d, muhash %v\n", name, s.height, block,
		sum.Coins, sum.Amount/coin, sum.Amount%coin, sum.MuHash)

	return err
}

// report prints the sum of the coins on disk, and then of those that Bitcoin Core
// would have.
func (r *reporter) report(name string, block *chainhash.Hash, s *summer) error {
	if err := r.print(name, block, s); err != nil {
		return err
	}
	log.Printf("%s: done in %v", name,
		time.Since(s.start).Round(time.Millisecond))
	if !r.blocks {
		return nil
	}
	log.Printf("%s: looking for outputs that btcd doesn't store, in %d blocks",
		name, s.height)
	n, err := s.addLeftOut(r.meta, r.workers)
	if errors.Is(err, ffldb.ErrNoBlock) {
		return fmt.Errorf("the result can't be compared with Bitcoin Core, "+
			"since some blocks are missing: %w", err)
	}
	if err != nil {
		return err
	}
	log.Printf("%s: there are %d of them", name, n)

	return r.print(name+", as Bitcoin Core counts", block, s)
}

// sumDatabase reports on the coins in the block database.
func (r *reporter) sumDatabase() error {
	height, hash, err := blockchain.SavedCoinsTip(r.meta)
	if err != nil {
		return err
	}
	s := newSummer(height)
	err = blockchain.ForEachSavedCoin(r.meta, r.workers, s.addEntry)
	if err != nil {
		return err
	}

	return r.report("database", &hash, s)
}

// sumStore reports on the coins in a coin store.
func (r *reporter) sumStore(dir string) error {
	snap, err := coinstore.OpenSnapshot(dir, r.workers)
	if err != nil {
		return err
	}
	defer snap.Release()
	height, hash := snap.Tip()
	at, ok, err := blockchain.SavedBlockHeight(r.meta, &hash)
	switch {
	case err != nil:
		return err

	// This is so after a sync that stopped before the chain was in the
	// database. The coins are complete nevertheless.
	case !ok:
		log.Printf("coin store: block %v is not in the best chain of the "+
			"node", hash)

	case at != height:
		return fmt.Errorf("block %v is at height %d in the database, but "+
			"at %d in the coin store", hash, at, height)
	}
	s := newSummer(height)
	if err := blockchain.ForEachStoredCoin(snap, s.addEntry); err != nil {
		return err
	}

	return r.report("coin store", &hash, s)
}

func run(out io.Writer, dir string, workers int, blocks bool) (err error) {
	// While this is open, no node can use the coin store either.
	meta, err := ffldb.OpenMetadata(filepath.Join(dir, databaseDir))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, meta.Close()) }()
	r := &reporter{out: out, meta: meta, workers: workers, blocks: blocks}

	height, hash, err := blockchain.SavedBestBlock(meta)
	if err != nil {
		return err
	}
	log.Printf("the best block of the node is %v at height %d", hash, height)

	// A directory without a manifest is what an interrupted conversion leaves.
	store := filepath.Join(dir, coinStoreDir)
	_, err = os.Stat(filepath.Join(store, "MANIFEST"))
	hasStore := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if hasStore {
		if err := r.sumStore(store); err != nil {
			return fmt.Errorf("coin store: %w", err)
		}
	}
	err = r.sumDatabase()
	if hasStore && errors.Is(err, blockchain.ErrCoinsUnfinished) {
		log.Printf("database: %v, and the node uses the coin store", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}

	return nil
}

func main() {
	workers := flag.Int("workers", runtime.GOMAXPROCS(0),
		"number of cores to use")
	blocks := flag.Bool("blocks", true, "read all blocks to include the "+
		"outputs that only Bitcoin Core stores")
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(),
			"usage: coinsum [-workers N] [-blocks=false] DIRECTORY\n\nDIRECTORY is the one "+
				"with %s in it, such as ~/.btcd/data/mainnet.\n",
			databaseDir)
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	err := run(os.Stdout, flag.Arg(0), max(*workers, 1), *blocks)
	if err != nil {
		log.Fatal(err)
	}
}
