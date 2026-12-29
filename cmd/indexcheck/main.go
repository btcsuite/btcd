// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Command indexcheck compares the index store of a stopped btcd node with random
// blocks of its database, and times the lookups.
//
//	indexcheck ~/.btcd/data/mainnet
//
// The argument is the directory that holds blocks_ffldb and txindex. For more
// samples, set -blocks. The number of transactions can be compared with that of
// getchaintxstats of Bitcoin Core at the same height.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
)

func run(dir string, blocks, addrs, workers int) (err error) {
	// The directory is named after the network.
	var params *chaincfg.Params
	name := filepath.Base(filepath.Clean(dir))
	for _, p := range []*chaincfg.Params{
		&chaincfg.MainNetParams, &chaincfg.TestNet3Params,
		&chaincfg.TestNet4Params, &chaincfg.SigNetParams,
		&chaincfg.SimNetParams, &chaincfg.RegressionNetParams,
	} {
		if p.Name == name || name == "testnet" && p.Name == "testnet3" {
			params = p
		}
	}
	if params == nil {
		return fmt.Errorf("%q isn't the name of a network", name)
	}
	index := filepath.Join(dir, "txindex")
	if _, err := os.Stat(index); err != nil {
		return err
	}
	db, err := database.Open(
		"ffldb", filepath.Join(dir, "blocks_ffldb"), params.Net,
	)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	start := time.Now()
	sum, err := indexers.CheckStore(db, params, index, blocks, addrs, workers,
		uint64(start.UnixNano()))
	if err != nil {
		return err
	}
	s := sum.Stats
	fmt.Printf("the index is right for all samples: %d blocks, %d "+
		"transactions, %d addresses (%v)\n", sum.Blocks, sum.Txs, sum.Addrs,
		time.Since(start).Round(time.Second))
	fmt.Printf("height %d, %d transactions, %d address entries with %d "+
		"transactions\n", s.Blocks-1, s.Txs, s.Addrs, s.Postings)
	fmt.Printf("%d bytes in %d files, %d for transactions and %d for "+
		"addresses, %d bytes of memory\n", s.DiskBytes, s.Runs, s.TxBytes,
		s.AddrBytes, s.MemoryBytes)
	for _, row := range []struct {
		name  string
		times []time.Duration
	}{
		{"first lookup of a transaction", sum.TxTimes},
		{"second lookup of a transaction", sum.TxAgain},
		{"newest 100 transactions of an address", sum.AddrTimes},
	} {
		if n := len(row.times); n > 0 {
			fmt.Printf("%s: median %v, 99%% below %v\n", row.name,
				row.times[n/2], row.times[n*99/100])
		}
	}

	return nil
}

func main() {
	blocks := flag.Int("blocks", 2000, "number of random blocks")
	addrs := flag.Int("addrs", 5,
		"transactions of each block whose addresses are checked")
	workers := flag.Int("workers", runtime.GOMAXPROCS(0),
		"number of blocks at the same time")
	flag.Parse()
	if flag.NArg() != 1 || *blocks < 1 || *addrs < 0 || *workers < 1 {
		fmt.Fprintln(os.Stderr, "usage: indexcheck [flags] DIR")
		flag.PrintDefaults()
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *blocks, *addrs, *workers); err != nil {
		log.Fatal(err)
	}
}
