// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Command deltasync is an experiment. It downloads a chain from several peers at
// once, validates it with netsync/fastsync, prints a summary of the resulting UTXO
// set, and exits. With -bitcoind it reads the blocks from the files of a bitcoind
// instead, which may be running.
//
// With -btcd it writes the blocks and the final state into the data directory of
// a btcd that has not synced yet. That btcd can then be started and follows the
// chain from there. Otherwise it shares no files with btcd.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/netsync/fastsync"
	"github.com/btcsuite/btclog"
)

var networks = map[string]*chaincfg.Params{
	"mainnet":  &chaincfg.MainNetParams,
	"testnet4": &chaincfg.TestNet4Params,
	"signet":   &chaincfg.SigNetParams,
	"regtest":  &chaincfg.RegressionNetParams,
}

func main() {
	var (
		opts    = fastsync.DefaultConfig()
		network = flag.String("net", "testnet4", "network to sync")
		btcd    = flag.String("btcd", "", "data directory of btcd for "+
			"this network, such as ~/.btcd/data/testnet4, to hand "+
			"the chain to. btcd must not run")
		connect = flag.String("connect", "", "comma-separated "+
			"addresses to use instead of the DNS seeds")
		stop = flag.Int("stop", 0, "last height to sync to, or 0 for "+
			"the best header")
		bury = flag.Int("bury", int(opts.Bury), "without -stop, the "+
			"number of blocks to leave out at the end, where the "+
			"chain may still change")
		profile = flag.String("profile", "", "address to serve pprof on")
	)
	flag.StringVar(&opts.Dir, "dir", "", "directory for all files")
	flag.IntVar(&opts.Peers, "peers", opts.Peers, "number of connections")
	flag.IntVar(&opts.Workers, "workers", opts.Workers,
		"number of cores to use")
	flag.IntVar(&opts.BufferMB, "buffer", opts.BufferMB, "megabytes of "+
		"blocks to hold in memory or have in flight")
	flag.BoolVar(&opts.SkipScripts, "skipscripts", false, "don't run "+
		"scripts")
	flag.DurationVar(&opts.CheckpointEvery, "checkpoint",
		opts.CheckpointEvery, "how often to save the progress, or 0 "+
			"for never")
	flag.BoolVar(&opts.Offline, "offline", false, "validate the stored "+
		"blocks again without a network")
	flag.StringVar(&opts.Bitcoind, "bitcoind", "", "blocks directory of a "+
		"bitcoind to read the chain from, without a network")
	maxLogs := flag.Int64("maxlogs", opts.MaxLogs/1e9, "gigabytes of disk for coins that "+
		"wait for the checks, or 0 for no limit")
	minFree := flag.Uint64("minfree", opts.MinFree/1e9, "gigabytes to leave free on the "+
		"disk. The sync stops there and can go on later")
	assume := flag.String("assumevalid", "", "hash of a block. If it is in "+
		"the chain, the scripts up to there are trusted")
	flag.Parse()
	if *assume != "" {
		hash, err := chainhash.NewHashFromStr(*assume)
		if err != nil {
			log.Fatal(err)
		}
		opts.AssumeValid = hash
	}

	opts.Params = networks[*network]
	if opts.Params == nil || opts.Dir == "" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	opts.MaxLogs, opts.MinFree = *maxLogs*1e9, *minFree*1e9
	opts.Stop, opts.Bury = int32(*stop), int32(*bury)
	if *connect != "" {
		opts.Connect = strings.Split(*connect, ",")
	}
	if *profile != "" {
		runtime.SetBlockProfileRate(int(time.Millisecond))
		runtime.SetMutexProfileFraction(100)
		go func() { log.Print(http.ListenAndServe(*profile, nil)) }()
	}

	// The database ends the process if the disk is full, and only its log
	// says why.
	backend := btclog.NewBackend(os.Stderr)
	dbLog := backend.Logger("BCDB")
	dbLog.SetLevel(btclog.LevelWarn)
	database.UseLogger(dbLog)
	fastsync.UseLogger(backend.Logger("FAST"))

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := run(ctx, opts, *btcd); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, opts fastsync.Config, btcd string) (err error) {
	if btcd == "" {
		return fastsync.Run(ctx, opts)
	}

	if err := os.MkdirAll(btcd, 0o700); err != nil {
		return err
	}
	path := filepath.Join(btcd, "blocks_ffldb")
	db, err := database.Open("ffldb", path, opts.Params.Net)
	var dbErr database.Error
	if errors.As(err, &dbErr) &&
		dbErr.ErrorCode == database.ErrDbDoesNotExist {

		db, err = database.Create("ffldb", path, opts.Params.Net)
	}
	if err != nil {
		return err
	}
	opts.DB = db
	err = fastsync.Run(ctx, opts)

	// Closing may write a lot, and with a full disk it may never return. So
	// the first error is reported before, and a success only after it.
	if err != nil {
		log.Printf("closing the database after an error: %v", err)
	}
	err = errors.Join(err, db.Close())
	if err == nil {
		log.Printf("btcd can start now. The files in %s are not "+
			"needed any more", opts.Dir)
	}

	return err
}
