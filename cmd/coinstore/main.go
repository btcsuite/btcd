// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Command coinstore converts the UTXO set of a btcd node to a coin store, without
// downloading anything. A node with --coinstore does the same by itself when it
// starts. This command can do it in another place, and compares all coins.
//
//	coinstore -net mainnet -db ~/.btcd/data/mainnet/blocks_ffldb -out coins
//
// With -check, it only compares a store with the UTXO set of a node, which must
// both have been closed at the same block.
//
// The node must not be running. Its database is only read, and stays as it is.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb" // The driver.
)

func run() (err error) {
	var (
		network = flag.String("net", "mainnet", "network of the node")
		from    = flag.String("db", "", "blocks_ffldb directory of the node")
		out     = flag.String("out", "", "directory for the coin store")
		check   = flag.String("check", "",
			"coin store to compare the database with")
		verify = flag.Bool("verify", true,
			"look up every coin of the database in the result")
	)
	flag.Parse()
	if *from == "" || (*out == "") == (*check == "") {
		return errors.New("-db and one of -out and -check are needed")
	}
	var params *chaincfg.Params
	for _, p := range []*chaincfg.Params{
		&chaincfg.MainNetParams, &chaincfg.TestNet3Params,
		&chaincfg.TestNet4Params, &chaincfg.SigNetParams,
		&chaincfg.RegressionNetParams, &chaincfg.SimNetParams,
	} {
		if p.Name == *network {
			params = p
		}
	}
	if params == nil {
		return fmt.Errorf("unknown network %q", *network)
	}

	db, err := database.Open("ffldb", *from, params.Net)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if *check != "" {
		return compare(db, *check)
	}

	start := time.Now()
	err = blockchain.ConvertCoins(db, *out, func(n int) error {
		if n%10_000_000 == 0 {
			log.Printf("%d coins read", n)
		}

		return nil
	})
	if err != nil {
		return err
	}
	store, err := coinstore.Open(*out, coinstore.DefaultOptions())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	st := store.Stats()
	log.Printf("converted %d coins at height %d to %d MB in %v",
		st.Coins, st.Height, st.DiskBytes>>20,
		time.Since(start).Round(time.Millisecond))
	if !*verify {
		return nil
	}

	return verifyStore(db, store)
}

func compare(db database.DB, dir string) (err error) {
	store, err := coinstore.Open(dir, coinstore.DefaultOptions())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	return verifyStore(db, store)
}

func verifyStore(db database.DB, store *coinstore.Store) error {
	start := time.Now()
	n, err := blockchain.VerifyCoins(db, store)
	if err != nil {
		return err
	}
	log.Printf("all %d coins are the same, checked in %v", n,
		time.Since(start).Round(time.Millisecond))

	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
