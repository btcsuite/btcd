// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Command coinbench measures how fast coins are loaded, looked up and changed in
// a database.
//
// Lookups only read from the disk if the system doesn't cache the database. On
// Linux, -memory limits what the process and its cache may use. That needs root
// and version 1 of cgroups; elsewhere, use systemd-run with -p MemoryMax.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	_ "net/http/pprof" // For -profile.
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/internal/coinbench"
)

// stores has the stores that can be measured.
var stores = map[string]func(dir string) (coinbench.Store, error){
	"ffldb":            coinbench.OpenFFLDB,
	"coinstore":        coinbench.OpenCoinStore,
	"coinstore-replay": coinbench.OpenCoinStoreReplay,
}

// limitMemory puts this process into a new cgroup with a limit in MiB.
func limitMemory(mib int64) error {
	dir := filepath.Join("/sys/fs/cgroup/memory",
		fmt.Sprintf("coinbench-%d", os.Getpid()))
	if err := os.Mkdir(dir, 0755); err != nil {
		return err
	}

	return errors.Join(
		os.WriteFile(filepath.Join(dir, "memory.limit_in_bytes"),
			fmt.Append(nil, mib<<20), 0),
		os.WriteFile(filepath.Join(dir, "cgroup.procs"),
			fmt.Append(nil, os.Getpid()), 0),
	)
}

func run() error {
	cfg := coinbench.Config{Out: os.Stdout}
	flag.StringVar(&cfg.Dir, "dir", "", "new directory for the store")
	flag.Uint64Var(&cfg.Coins, "coins", 40_000_000,
		"coins to start with; mainnet has about 165 million")
	flag.IntVar(&cfg.Journals, "journals", 0,
		"spend journal entries of 220 KB to start with")
	flag.IntVar(&cfg.Lookups, "lookups", 100_000,
		"coins to look up in each phase")
	flag.IntVar(&cfg.Blocks, "blocks", 600, "blocks to connect")
	flag.IntVar(&cfg.FlushEvery, "flushevery", 100,
		"blocks between flushes of the coins")
	flag.IntVar(&cfg.Readers, "readers", 1,
		"goroutines that look up the coins of a block")
	flag.BoolVar(&cfg.CoinsOnly, "coinsonly", false,
		"leave out the spend journals of the blocks")
	store := flag.String("store", "ffldb", "store to measure")
	memory := flag.Int64("memory", 0,
		"limit in MiB for the process and the cache of its files")
	profile := flag.String("profile", "", "address to serve profiles at")
	flag.Parse()

	open, ok := stores[*store]
	switch {
	case !ok:
		return fmt.Errorf("unknown store %q", *store)
	case cfg.Dir == "":
		return errors.New("-dir is missing")
	case cfg.Coins < numLookupPhases*uint64(cfg.Lookups):
		return fmt.Errorf("%d lookups need %d coins", cfg.Lookups,
			numLookupPhases*cfg.Lookups)
	case cfg.FlushEvery < 1 || cfg.Readers < 1 || cfg.Lookups < 1 ||
		cfg.Blocks < 1:

		return errors.New("counts must be positive")
	}
	cfg.Open = open
	entries, err := os.ReadDir(cfg.Dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s is not empty", cfg.Dir)
	}
	if err := os.MkdirAll(cfg.Dir, 0700); err != nil {
		return err
	}
	if *memory > 0 {
		if err := limitMemory(*memory); err != nil {
			return fmt.Errorf("unable to limit the memory: %w", err)
		}
	}
	if *profile != "" {
		go func() { log.Print(http.ListenAndServe(*profile, nil)) }()
	}

	return coinbench.Run(cfg)
}

// numLookupPhases is the number of phases that each look up other coins, with
// some room for the coins that blocks spend.
const numLookupPhases = 10

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
