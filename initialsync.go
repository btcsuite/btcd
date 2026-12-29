// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/netsync/fastsync"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// fastSyncDirName is the directory below the data directory for what
	// the sync only needs until it is done.
	fastSyncDirName = "fastsync"

	// fastSyncBury is the number of blocks that are left for the normal
	// sync, which can handle a reorganization.
	fastSyncBury = 144

	// fastSyncPeers is the number of connections to download from.
	fastSyncPeers = 24

	// fastSyncCatchUp is the least number of blocks that a chain has to be
	// behind to catch up with the fast sync.  It is a guess, to be set by
	// timing both on a real gap.
	fastSyncCatchUp = 500

	// fastSyncCatchUpAge is how old the best block has to be for btcd to
	// look for headers before it starts.  It takes about fastSyncCatchUp
	// blocks.
	fastSyncCatchUpAge = 72 * time.Hour

	// fastSyncRetry is how long to wait before the network is tried again.
	fastSyncRetry = 30 * time.Second

	// fastSyncGCPercent is the garbage collection target during the sync.
	// The one for normal operation saves memory, but takes about a quarter
	// of the time of the sync.
	fastSyncGCPercent = 100

	// fastSyncMinMemory is the memory that a machine needs for the sync of
	// mainnet, whose blocks and coins are the largest.  This is an estimate
	// for machines that are sold with 6 GB.
	fastSyncMinMemory = 5 << 30
)

// initialRPC answers the RPC requests until the server takes over.
var initialRPC = new(warmupServer)

// fastSyncSimNet is set by the linker for tests, which have no other network
// with peers.
var fastSyncSimNet string

// noFastSync returns the reason to use only the normal sync for an empty
// database, or an empty string if there is none.
func noFastSync(goos string, memory uint64) string {
	seeds := !cfg.DisableDNSSeed && len(activeNetParams.DNSSeeds) > 0
	switch {
	case cfg.NoFastSync:
		return "--nofastsync is set"

	case goos == "windows":
		// Its files are renamed while they are open, and it makes the
		// names in a directory durable, which Windows doesn't allow.
		return "the fast one doesn't work on Windows"

	case cfg.RegressionTest, cfg.SimNet && fastSyncSimNet == "":
		// The first node of such a network has nobody to wait for.
		return "the network is a private one"

	case !seeds && len(cfg.ConnectPeers)+len(cfg.AddPeers) == 0:
		// The server can still be told some, or be connected to.
		return "no peers are configured"

	case activeNetParams.Net == wire.MainNet && memory > 0 &&
		memory < fastSyncMinMemory:

		return fmt.Sprintf("the fast one needs %d GB of memory",
			fastSyncMinMemory>>30)
	}

	return ""
}

// runFastSync syncs a chain that is still at the genesis block, or one with a
// coin store that is far behind, to one near the tip, before the server starts
// and does the rest.  If that isn't possible, it leaves all of it to the server.
// An error means that btcd can't go on at all.
//
// The warmup server may answer RPC requests afterwards, until its method stop is
// called.  That may be done at any time.
func runFastSync(db database.DB, warmup *warmupServer,
	interrupt <-chan struct{}) error {

	dir := filepath.Join(cfg.DataDir, fastSyncDirName)
	height, err := blockchain.FetchBestHeight(db)
	if err != nil {
		return err
	}
	memory := systemMemory()
	reason := noFastSync(runtime.GOOS, memory)
	minBehind, minAge := catchUpLimits()
	catchUp := height > 0
	if catchUp {
		tipTime, err := blockchain.FetchBestBlockTime(db)
		if err != nil {
			return err
		}
		if reason != "" || time.Since(tipTime) < minAge {
			// The database is durable by now, so nothing here is
			// needed.
			return os.RemoveAll(dir)
		}
	} else if reason != "" {
		syncLog.Infof("Using the normal sync from the start, since %s",
			reason)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-interrupt:
			cancel()
		case <-ctx.Done():
		}
	}()

	if !cfg.DisableRPC {
		listeners, err := setupRPCListeners()
		if err != nil {
			return err
		}
		warmup.start(listeners)
	}

	opts := fastsync.DefaultConfig()
	opts.Params, opts.Dir, opts.DB = activeNetParams.Params, dir, db
	opts.Connect, opts.AddPeers = cfg.ConnectPeers, cfg.AddPeers
	opts.NoSeeds = cfg.DisableDNSSeed
	opts.Dial, opts.Lookup = fastSyncDial, btcdLookup
	opts.Peers = min(fastSyncPeers, max(cfg.MaxPeers, 1))
	opts.Bury, opts.AssumeValid = fastSyncBury, cfg.assumeValid
	opts.Memory = memory
	opts.CoinDir, opts.BadBlockDir = coinDir(), cfg.LogDir
	opts.DefaultCoinDir = defaultCoinDir(runtime.GOOS)
	opts.CoinStoreForNew = opts.DefaultCoinDir != ""
	opts.PruneTarget = cfg.Prune * 1024 * 1024
	opts.SpendFiles, opts.NoSpendFiles = cfg.SpendFiles, cfg.NoSpendFiles
	opts.SpendFilesForNew = true
	if catchUp {
		opts.CatchUp = minBehind
	}
	switch {
	case cfg.NoCFilters, catchUp:
		// After a catch-up, the server adds the new blocks to the
		// indexes.

	case cfg.FilterStore:
		index := indexers.NewFilterIndex(
			filterDir(), db, opts.Params, nil,
		)
		defer func() {
			if err := index.Close(); err != nil {
				syncLog.Errorf("Unable to close the filter "+
					"store: %v", err)
			}
		}()
		opts.Indexes = append(opts.Indexes, index)

	default:
		opts.Indexes = append(opts.Indexes, indexers.NewCfIndex(
			db, opts.Params,
		))
	}
	if !catchUp && cfg.IndexStore && (cfg.TxIndex || cfg.AddrIndex) {
		index := indexers.NewStoreIndex(
			indexDir(), db, opts.Params, cfg.AddrIndex, nil,
		)
		if memory > 0 {
			index.SetMemory(memory)
		}
		defer func() {
			if err := index.Close(); err != nil {
				syncLog.Errorf("Unable to close the index "+
					"store: %v", err)
			}
		}()
		opts.Indexes = append(opts.Indexes, index)
	}
	opts.Progress = func(p fastsync.Progress) { warmup.progress.Store(&p) }
	if !cfg.DisableCheckpoints {
		opts.Checkpoints = mergeCheckpoints(
			opts.Params.Checkpoints, cfg.addCheckpoints,
		)
	} else {
		params := *opts.Params
		params.Checkpoints = nil
		opts.Params = &params
	}

	if os.Getenv("GOGC") == "" {
		defer debug.SetGCPercent(debug.SetGCPercent(fastSyncGCPercent))
	}
	if os.Getenv("GOMEMLIMIT") == "" && memory > 0 {
		// Rather collect garbage more often than run out of memory.  The
		// rest is for the system and its cache of the files.
		defer debug.SetMemoryLimit(
			debug.SetMemoryLimit(int64(memory / 4 * 3)),
		)
	}

	if catchUp {
		syncLog.Infof("The best block is old, so the fast sync looks " +
			"how far behind it is.  --nofastsync turns this off")
	} else {
		syncLog.Infof("Syncing the chain with the fast sync, up to %d "+
			"blocks below the tip.  --nofastsync turns it off",
			fastSyncBury)
	}
	for {
		err := fastsync.Run(ctx, opts)
		switch {
		case err == nil:
			// Run has flushed the database.
			warmup.synced.Store(true)
			return os.RemoveAll(dir)

		case ctx.Err() != nil:
			syncLog.Infof("The sync goes on when btcd is started " +
				"again")
			return nil

		case errors.Is(err, fastsync.ErrNoCatchUp):
			syncLog.Infof("The normal sync goes on: %v", err)
			return os.RemoveAll(dir)

		case errors.Is(err, fastsync.ErrNoPeers) && catchUp:
			// The server has a chain to work with meanwhile.
			syncLog.Warnf("The normal sync goes on: %v", err)
			return nil

		case errors.Is(err, fastsync.ErrShortChain):
			syncLog.Infof("The chain is too short for the fast sync")
			return nil

		case errors.Is(err, fastsync.ErrNoPeers):
			syncLog.Warnf("%v, trying again in %v.  With "+
				"--nofastsync btcd starts without peers", err,
				fastSyncRetry)
			select {
			case <-time.After(fastSyncRetry):
			case <-ctx.Done():
				return nil
			}

		case fastsync.Resumable(err):
			return fmt.Errorf("fast sync: %w", err)

		default:
			// The normal sync can go to another branch if there is
			// an invalid block, and has its own way to say what is
			// wrong.
			syncLog.Errorf("The fast sync has failed, so the "+
				"normal sync takes over: %v", err)
			return nil
		}
	}
}

// catchUpLimits returns how far a chain has to be behind to catch up with the
// fast sync, in blocks and in the age of its best one.
func catchUpLimits() (int32, time.Duration) {
	// The blocks of tests are few, and new or even from the near future.
	if fastSyncSimNet != "" {
		return fastSyncBury + 1, -24 * time.Hour
	}

	return fastSyncCatchUp, fastSyncCatchUpAge
}

// fastSyncDial connects through the proxy that is configured for an address.
func fastSyncDial(network, addr string, timeout time.Duration) (net.Conn,
	error) {

	if strings.Contains(addr, ".onion:") {
		return cfg.oniondial(network, addr, timeout)
	}

	return cfg.dial(network, addr, timeout)
}

// warmupServer answers RPC requests until the real server can.  It knows the
// command stop, and rejects all others with the error that Bitcoin Core has for
// a node that is starting.
type warmupServer struct {
	progress atomic.Pointer[fastsync.Progress]
	synced   atomic.Bool
	http     *http.Server
	auth     rpcServer
}

func (s *warmupServer) start(listeners []net.Listener) {
	s.auth.setAuth()
	s.http = &http.Server{
		Handler:     s,
		ReadTimeout: time.Second * rpcAuthTimeoutSeconds,
	}
	for _, listener := range listeners {
		rpcsLog.Infof("RPC server listening on %s during the sync",
			listener.Addr())
		go func() { _ = s.http.Serve(listener) }()
	}
}

// stop closes the listeners, so that the real server can take the addresses.
func (s *warmupServer) stop() {
	if s == nil || s.http == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if s.http.Shutdown(ctx) != nil {
		_ = s.http.Close()
	}
}

// status describes the progress for the error message.
func (s *warmupServer) status() string {
	if s.synced.Load() {
		return "Building the indexes..."
	}
	p := s.progress.Load()
	if p == nil {
		return "Syncing the headers..."
	}

	return fmt.Sprintf("Syncing the chain: %d of %d blocks downloaded, %d "+
		"checked, up to header %d", p.Blocks, p.Tip-p.Base, p.Checked,
		p.Headers)
}

// ServeHTTP implements http.Handler.
func (s *warmupServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, isAdmin, err := s.auth.checkAuth(r, true)
	if err != nil {
		jsonAuthFail(w)
		return
	}
	if r.URL.Path == "/ws" {
		http.Error(w, "503 "+s.status(), http.StatusServiceUnavailable)
		return
	}
	var body json.RawMessage
	err = json.NewDecoder(
		http.MaxBytesReader(w, r.Body, maxRPCRequestSize),
	).Decode(&body)
	if err != nil {
		http.Error(w, "400 "+err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Type", "application/json")
	if !bytes.HasPrefix(body, batchedRequestPrefix) {
		_, _ = w.Write(append(s.reply(body, isAdmin), '\n'))
		return
	}
	var batch, replies []json.RawMessage
	if err := json.Unmarshal(body, &batch); err != nil {
		http.Error(w, "400 "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, request := range batch {
		replies = append(replies, s.reply(request, isAdmin))
	}
	raw, _ := json.Marshal(replies)
	_, _ = w.Write(append(raw, '\n'))
}

// reply returns the answer to one request.
func (s *warmupServer) reply(raw json.RawMessage, isAdmin bool) []byte {
	var (
		request btcjson.Request
		result  any
		rpcErr  error
	)
	err := json.Unmarshal(raw, &request)
	switch {
	case err != nil:
		rpcErr = btcjson.NewRPCError(btcjson.ErrRPCParse.Code,
			fmt.Sprintf("Failed to parse request: %v", err))

	case request.Method == "stop" && isAdmin:
		result = "btcd stopping."
		go func() { shutdownRequestChannel <- struct{}{} }()

	default:
		rpcErr = btcjson.NewRPCError(btcjson.ErrRPCInWarmup, s.status())
	}
	if request.Jsonrpc == "" {
		// This is what clients of Bitcoin Core may send.
		request.Jsonrpc = btcjson.RpcVersion1
	}
	reply, err := createMarshalledReply(
		request.Jsonrpc, request.ID, result, rpcErr,
	)
	if err != nil {
		rpcsLog.Errorf("Failed to create reply: %v", err)
		return []byte("null")
	}

	return reply
}
