// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package fastsync syncs a chain from its genesis block, or one with a coin store
// from a block that it is far past. It downloads the blocks from several peers at
// once, validates them with blockchain/deltasync, and moves the database of btcd
// to the new state. From there btcd goes on by itself.
package fastsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/blockchain/deltasync"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/netsync/blockfetch"
	"github.com/btcsuite/btcd/wire/v2"
)

// Config configures a sync.
type Config struct {
	// Params are those of the network.
	Params *chaincfg.Params

	// Checkpoints replaces the checkpoints of the network.
	Checkpoints []chaincfg.Checkpoint

	// Dir is the directory for all files that are only needed until the sync
	// is done.
	Dir string

	// BadBlockDir is where the first few blocks that fail their check are
	// saved, to find out what was wrong with them. If it is empty, they
	// aren't saved.
	BadBlockDir string

	// DB is the database of a btcd that has not synced yet, to move to the
	// new state. If it is nil, the outcome is only summarized.
	DB database.DB

	// CoinDir is where the coin store of the chain is, as in
	// blockchain.Config. If it is empty, the coins go to the DB.
	CoinDir string

	// DefaultCoinDir and CoinStoreForNew are as in blockchain.Config.
	DefaultCoinDir  string
	CoinStoreForNew bool

	// SpendFiles, NoSpendFiles and SpendFilesForNew say where the spent outputs
	// of each block are kept, as in blockchain.Config.
	SpendFiles, NoSpendFiles, SpendFilesForNew bool

	// Indexes are filled during the sync if there is a DB.
	Indexes []blockchain.HandoffIndex

	// CatchUp is the least number of blocks that a DB which is past its
	// genesis block has to be behind the best header, to go on from there
	// with this sync. If it is zero, such a DB is refused. That needs a coin
	// store. All its new blocks are kept, whatever PruneTarget says, and the
	// Indexes are left alone.
	CatchUp int32

	// PruneTarget is the size in bytes to keep the block files of the DB
	// under, by deleting old blocks during the sync. If it is zero, all
	// blocks stay. They can take several GB more, for the blocks between two
	// checkpoints and those whose coins are not known yet. This needs a DB
	// and CheckpointEvery.
	PruneTarget uint64

	// Connect has the addresses to connect to. If it is empty, the DNS seeds
	// are asked for some, unless NoSeeds is set, and AddPeers are tried too.
	Connect, AddPeers []string
	NoSeeds           bool

	// Dial and Lookup reach other nodes and the DNS. They default to those
	// of the package net.
	Dial   func(network, addr string, timeout time.Duration) (net.Conn, error)
	Lookup func(host string) ([]net.IP, error)

	// Peers is the number of connections. Apart from Connect and AddPeers,
	// each goes to another network, by addrmgr.GroupKey. Workers is the number
	// of cores to use.
	Peers, Workers int

	// Stop is the last height to sync to. If it is zero, that is the best
	// header but for the last Bury ones, where the chain may still change.
	Stop, Bury int32

	// BufferMB is the number of megabytes of memory for blocks that were
	// downloaded and are not checked and stored yet, or that are in flight. A
	// block takes about three times its serialized size. One more block for
	// each peer can wait.
	BufferMB int

	// Memory is the number of bytes of memory that the machine has. With less
	// than fullMemory, the sync uses smaller buffers, and is slower. With
	// more, the one for downloaded blocks is larger. Zero means that it is
	// unknown.
	Memory uint64

	// SkipScripts trusts all scripts. This isn't allowed with a DB.
	SkipScripts bool

	// AssumeValid is a block whose scripts, and those of its ancestors, are
	// trusted if it is in the best header chain. Nil means none, but scripts
	// up to the last checkpoint are never checked. See deltasync.Config.
	AssumeValid *chainhash.Hash

	// Offline validates the stored blocks again without a network.
	Offline bool

	// Bitcoind is the blocks directory of a bitcoind. If it is set, the sync
	// takes all headers and blocks from there and uses no network. These
	// files are only read.
	Bitcoind string

	// MaxLogs limits the disk space for coins that wait for the checks of
	// their blocks. See deltasync.Config.
	MaxLogs int64

	// MinFree is the number of bytes to leave free on the disk with Dir. The
	// sync stops with ErrDiskSpace when there is less, and can go on later
	// from there. Zero turns this off.
	MinFree uint64

	// CheckpointEvery is how often to save the progress, for a later sync
	// with the same Dir. With zero, a later sync only finds the blocks.
	CheckpointEvery time.Duration

	// Progress is called every few seconds, and when the sync gets to the
	// blocks. It may be nil.
	Progress func(Progress)

	// tune is set by tests, whose chains are short.
	tune func(*deltasync.Config)
}

// Progress says how far a sync is.
type Progress struct {
	// Headers is the height of the best header, and Tip the height that the
	// sync goes to. It is zero while the headers are being synced. Base is
	// the height that the sync goes on from.
	Headers, Tip, Base int32

	// Blocks counts the blocks whose inputs and outputs are known, in any
	// order, and Checked the ones that have passed all checks, given that
	// those before them are valid.
	Blocks, Checked int64
}

// DefaultConfig returns the settings that suit most machines.
func DefaultConfig() Config {
	return Config{
		Peers: 24, Workers: runtime.NumCPU(), Bury: 6, BufferMB: 768,
		Dial: net.DialTimeout, Lookup: net.LookupIP,
		CheckpointEvery: time.Minute,
		MaxLogs:         64e9, MinFree: 5e9,
	}
}

// ErrShortChain is returned if all blocks are so close to the tip that the chain
// may still change there.
var ErrShortChain = errors.New("the chain is too short")

// ErrNoCatchUp is returned if a DB that is past its genesis block can't or need
// not catch up with this sync. btcd has to do that itself. The DB is as usable as
// before, though blocks that the best header chain has left may be disconnected.
var ErrNoCatchUp = errors.New("not catching up with the fast sync")

// ErrNoPeers is returned if no peer has sent any headers.
var ErrNoPeers = errors.New("no peer has sent its headers")

// ErrDiskSpace is returned if less than MinFree is left on the disk.
var ErrDiskSpace = errors.New("too little disk space is left")

// Resumable returns whether another call of Run can go on where the one that
// returned the error has ended. That is so for problems with the disk, and for
// the end of the context, but not for an invalid chain.
func Resumable(err error) bool { return deltasync.Resumable(err) }

// Run syncs to the height that the configuration asks for. An error or the end
// of the context leaves the database at its genesis block, or where it was if it
// was catching up.
func Run(ctx context.Context, opts Config) error {
	return run(ctx, &opts)
}

func run(ctx context.Context, opts *Config) (err error) {
	if opts.DB != nil && opts.SkipScripts {
		return errors.New("btcd would take blocks for valid whose " +
			"scripts were skipped")
	}
	if opts.Dial == nil {
		opts.Dial = net.DialTimeout
	}
	if opts.Lookup == nil {
		opts.Lookup = net.LookupIP
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return err
	}
	chain, err := openHeaders(opts)
	if err != nil {
		return err
	}

	// Cleaning up may write a lot, and with a full disk it may never return.
	// So the first error is reported before.
	reported := false
	report := func() {
		if err != nil && !reported {
			log.Infof("cleaning up after an error: %v", err)
			reported = true
		}
	}
	defer func() {
		report()
		err = errors.Join(err, chain.Close())
	}()
	height := chain.BestSnapshot().Height
	if height > 0 {
		if opts.CatchUp <= 0 {
			return fmt.Errorf("btcd is at height %d already, and "+
				"goes on from there by itself", height)
		}
		if err := canCatchUp(opts, chain); err != nil {
			return err
		}
	}
	begin := time.Now()
	archive, closeArchive, err := openBlocks(opts, chain)
	if err != nil {
		return err
	}
	defer func() { _ = closeArchive() }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var pool *peerPool
	if !opts.Offline && opts.Bitcoind == "" {
		pool = newPeerPool(ctx, opts, chain)
		if err := pool.syncHeaders(ctx); err != nil {
			return err
		}

		// A checkpoint is of no use without them.
		if err := chain.file.Sync(); err != nil {
			return err
		}
	}
	_, best := chain.BestHeader()
	log.Infof("headers up to height %d after %v", best,
		time.Since(begin).Round(time.Millisecond))

	var base *blockchain.TipCoins
	if height > 0 {
		base, err = catchUpBase(opts, chain, height, best)
		if err != nil {
			return err
		}
		defer base.Release()
	}

	state := filepath.Join(opts.Dir, "state")
	savedTip, joined := deltasync.SavedTip(state)
	tip := chooseTip(opts, best, savedTip, joined)
	if tip < 1 {
		return ErrShortChain
	}
	from := int32(0)
	if base != nil {
		from = base.Height()
		if tip <= from {
			return fmt.Errorf("%w: the last %d blocks are left to "+
				"btcd", ErrNoCatchUp, opts.Bury)
		}
		log.Infof("catching up on %d blocks, from height %d to %d",
			tip-from, from, tip)
	}
	cfg := deltasync.DefaultConfig()
	cfg.Chain, cfg.Archive = chain.BlockChain, archive
	var store *deltasync.ChainStore
	if opts.DB != nil {
		// Blocks that are in the archive already are copied, and new
		// ones don't go there.
		var handoff blockchain.HandoffConfig
		if base == nil {
			handoff.Indexes = opts.Indexes
			handoff.PruneTarget = opts.PruneTarget
		}
		store, err = deltasync.NewChainStore(
			chain.BlockChain, tip, archive, handoff,
		)
		if err != nil {
			return err
		}
		defer func() {
			report()
			err = errors.Join(err, store.Abort())
		}()
		cfg.Archive, cfg.Verified = store, store.Verified
		cfg.Restored = store.Restored
		if handoff.PruneTarget > 0 {
			cfg.Release = store.Release
			cfg.MaxUnchecked = int64(opts.PruneTarget)
		}
		load := store.Joined(opts.Workers, opts.share(coinMemory))
		cfg.Joined = func(ctx context.Context,
			utxos *coindelta.Delta) error {

			start := time.Now()
			if base != nil {
				// They are written at the end.
				log.Infof("all inputs have coins: %d new ones, "+
					"%d old ones spent", utxos.NumCreates(),
					utxos.NumSpends())

				return load(ctx, utxos)
			}
			log.Infof("all inputs have coins, writing %d coins "+
				"while the checks go on", utxos.NumCreates())
			err := load(ctx, utxos)
			if err != nil {
				return err
			}
			log.Infof("wrote the coins in %v",
				time.Since(start).Round(time.Millisecond))

			return nil
		}
	}
	cfg.Dir, cfg.CheckpointEvery = state, opts.CheckpointEvery
	if base != nil {
		cfg.Base = base
	}
	if base == nil && opts.PruneTarget > 0 && opts.CheckpointEvery > pruneEvery {
		cfg.CheckpointEvery = pruneEvery
	}
	cfg.Tip, cfg.Workers = tip, opts.Workers
	cfg.SkipScripts, cfg.MaxLogs = opts.SkipScripts, opts.MaxLogs
	cfg.AssumeValid = opts.AssumeValid
	cfg.SpillAt = max(minSpillAt, int(opts.share(int64(cfg.SpillAt))))
	if opts.tune != nil {
		opts.tune(&cfg)
	}
	logScripts(&cfg)
	pipeline, err := deltasync.New(cfg)
	if err != nil {
		return err
	}

	if err := pipeline.Discarded(); err != nil {
		log.Infof("starting over with the stored blocks: %v", err)
	}
	if stats := pipeline.Stats(); stats.Joined > 0 {
		log.Infof("going on with %d blocks joined and %d checked",
			stats.Joined, stats.Verified)
	}

	d := newDownload(opts, chain, cfg.Archive, pipeline, from, tip)
	start := time.Now()
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	wg.Go(func() {
		if err := d.run(ctx, pool); err != nil {
			log.Infof("download: %v", err)
			pipeline.Stop()
		}
	})
	wg.Go(func() { d.report(ctx, start) })
	defer context.AfterFunc(ctx, pipeline.Stop)()
	guard := make(chan error, 1)
	go func() {
		err := guardSpace(opts, pipeline.Failed())
		if err != nil {
			pipeline.Stop()
		}
		guard <- err
	}()

	result, err := pipeline.Wait()
	guardErr := <-guard
	if err != nil {
		return errors.Join(guardErr, err)
	}
	defer func() { _ = result.UTXOs.Close() }()
	took := time.Since(start)
	d.log(start)
	stats := result.Stats
	log.Infof("valid up to height %d after %v, or %v with headers", tip,
		took.Round(time.Millisecond),
		time.Since(begin).Round(time.Millisecond))
	log.Infof("%d builds in %v and %d merges in %v of core time, %d "+
		"entries copied into %d MB of files, %v of core time for checks with coins, %d "+
		"shares of blocks taken by idle cores",
		stats.Engine.Builds,
		stats.Engine.BuildTime.Round(time.Millisecond),
		stats.Engine.Merges,
		stats.Engine.MergeTime.Round(time.Millisecond),
		stats.Engine.Copied, stats.Engine.Written/1e6,
		stats.VerifyTime.Round(time.Millisecond),
		stats.Shares)
	log.Infof("%d ranges resolved early in %v of core time, %d entries "+
		"read", stats.Engine.Resolves,
		stats.Engine.ResolveTime.Round(time.Millisecond),
		stats.Engine.Read)

	// Only a whole set can be summarized.
	if base == nil {
		if err := logSummary(opts, chain, result.UTXOs, tip); err != nil {
			return err
		}
	}

	if store == nil {
		return errors.Join(cfg.Archive.Sync(), os.RemoveAll(state))
	}

	handStart := time.Now()
	err = store.Finish()
	if err != nil {
		return err
	}
	log.Infof("handed the chain to btcd in %v",
		time.Since(handStart).Round(time.Millisecond))

	// The database can do without the other files once the last transaction
	// is on disk.
	if flusher, ok := opts.DB.(database.Flusher); ok {
		if err := flusher.Flush(); err != nil {
			return err
		}
		return os.RemoveAll(state)
	}

	return nil
}

// logSummary logs what gettxoutsetinfo of Bitcoin Core would say.
func logSummary(opts *Config, chain *headerChain, utxos *coindelta.Delta,
	tip int32) error {

	start := time.Now()
	sum, err := deltasync.Summarize(utxos, opts.Workers)
	if err != nil {
		return err
	}
	hash, err := chain.HeaderHashByHeight(tip)
	if err != nil {
		return err
	}
	log.Infof("height %d, block %v, txouts %d, total_amount %.8f, muhash "+
		"%v (hashed in %v)", tip, hash, sum.Coins,
		float64(sum.Amount)/btcutil.SatoshiPerBitcoin, sum.MuHash,
		time.Since(start).Round(time.Millisecond))

	return nil
}

// canCatchUp returns ErrNoCatchUp for a chain that never can, which saves the
// sync of the headers.
func canCatchUp(opts *Config, chain *headerChain) error {
	if opts.DB == nil || opts.Offline || opts.Bitcoind != "" {
		return fmt.Errorf("%w: that takes a database and a network",
			ErrNoCatchUp)
	}
	coins, err := chain.TipCoins()
	if errors.Is(err, blockchain.ErrNoCoinStore) {
		return fmt.Errorf("%w: %w", ErrNoCatchUp, err)
	}
	if err != nil {
		return err
	}
	coins.Release()

	return nil
}

// catchUpBase returns the coins to go on from, once the headers are there. The
// chain is at the given height, and the best header at best.
func catchUpBase(opts *Config, chain *headerChain,
	height, best int32) (*blockchain.TipCoins, error) {

	if best-height < opts.CatchUp {
		return nil, fmt.Errorf("%w: only %d blocks behind",
			ErrNoCatchUp, best-height)
	}

	// Blocks of another branch have to go first. That the headers are far
	// ahead is what makes this safe without having seen the blocks.
	stale, err := chain.DisconnectStale()
	if err != nil {
		return nil, err
	}
	if stale > 0 {
		log.Infof("disconnected %d blocks that the best header chain "+
			"has left", stale)
	}

	return chain.TipCoins()
}

// openBlocks opens the store that has or gets the blocks, and returns the function
// that closes it. If that is a bitcoind's, the chain gets its headers.
func openBlocks(opts *Config, chain *headerChain) (deltasync.BlockStore,
	func() error, error) {

	if opts.Bitcoind == "" {
		archive, err := deltasync.OpenArchive(
			filepath.Join(opts.Dir, "blocks"),
		)
		if err != nil {
			return nil, nil, err
		}

		return archive, archive.Close, nil
	}

	blocks, err := deltasync.OpenBitcoindBlocks(
		opts.Bitcoind, opts.Params.Net,
	)
	if err != nil {
		return nil, nil, err
	}
	log.Infof("bitcoind has %d blocks with %d MB, without its last file",
		blocks.Len(), blocks.Bytes()/1e6)
	err = chain.add(blocks.Headers(*opts.Params.GenesisHash))
	if err == nil {
		err = chain.file.Sync()
	}
	if err != nil {
		return nil, nil, err
	}
	blocks.Use(chain.HeaderHashByHeight)

	return blocks, func() error { return nil }, nil
}

// logScripts says which scripts are not checked.
func logScripts(cfg *deltasync.Config) {
	trusted := deltasync.TrustedTo(cfg)
	if cfg.AssumeValid != nil {
		height, err := cfg.Chain.HeaderHeightByHash(*cfg.AssumeValid)
		if err != nil || trusted < min(height, cfg.Tip) {
			log.Warnf("the block to assume valid, %v, is not in the "+
				"best chain or too close to its end",
				cfg.AssumeValid)
		}
	}
	switch {
	case cfg.SkipScripts:
		log.Infof("no scripts are checked")
	case trusted > 0:
		log.Infof("scripts up to height %d are trusted, and the later "+
			"ones are checked", trusted)
	default:
		log.Infof("all scripts are checked")
	}
}

// guardSpace returns ErrDiskSpace as soon as there is less than MinFree on the
// disk, or nil when done is closed.
func guardSpace(opts *Config, done <-chan struct{}) error {
	if opts.MinFree == 0 {
		return nil
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		free, err := freeSpace(opts.Dir)
		if err != nil {
			return err
		}
		if free < opts.MinFree {
			return fmt.Errorf("%w: %d MB", ErrDiskSpace, free/1e6)
		}
		select {
		case <-ticker.C:
		case <-done:
			return nil
		}
	}
}

// chooseTip returns the height to sync to, given the best header, and the tip of
// an earlier sync with whether all of its blocks were joined.
//
// It only makes sense to raise the tip while blocks are still being joined.
// After that the coins may be on their way into the database, and those of
// another tip would be different ones.
func chooseTip(opts *Config, best, saved int32, joined bool) int32 {
	switch {
	case opts.Stop > 0:
		return opts.Stop
	case joined && saved <= best:
		return saved
	default:
		return best - opts.Bury
	}
}

// pruneEvery bounds how long blocks stay that could be deleted.
const pruneEvery = 15 * time.Second

// coinMemory is the number of bytes of coins to hold while they are handed to
// btcd.
const coinMemory = 2 << 30

// fullMemory is the memory of a machine that has enough for the default buffers.
// On mainnet with 32 cores, the sync took 14.5 GB while it downloaded blocks, and
// about half of that was garbage.
const fullMemory = 16 << 30

// minSpillAt is the least number of entries from which on a delta is kept on disk.
// Below it, a smaller machine would save little memory and write much more.
const minSpillAt = 1_000_000

// share returns the size for a buffer that has the given size on a machine with
// fullMemory.
func (c *Config) share(size int64) int64 {
	if c.Memory == 0 || c.Memory >= fullMemory {
		return size
	}

	return int64(float64(size) * float64(c.Memory) / fullMemory)
}

// maxBlockBuffer is the most that blockBuffer returns by itself. In simulations with
// blocks of 1.6 MB, 24 peers could use it to download at 5 Gbit/s.
const maxBlockBuffer = 2 << 30

// blockBuffer returns the memory for blocks. Unlike the other buffers, it grows with
// the memory of the machine, because it limits the speed of the download: every peer
// needs some blocks in flight all the time.
func (c *Config) blockBuffer() int {
	size := int64(c.BufferMB) << 20
	if c.Memory <= fullMemory {
		return int(c.share(size))
	}
	larger := float64(size) * float64(c.Memory) / fullMemory

	return int(max(size, int64(min(larger, maxBlockBuffer))))
}

// headerChain is a BlockChain that is used for its headers only, until its state
// is replaced at the end. The headers are kept in a flat file.
type headerChain struct {
	*blockchain.BlockChain
	db   database.DB
	file *os.File

	// owned tells that Close has to close the database.
	owned bool
}

func openHeaders(opts *Config) (*headerChain, error) {
	// Without the database of btcd, make one that is only used for headers.
	db := opts.DB
	if db == nil {
		path := filepath.Join(opts.Dir, "chain")
		if err := os.RemoveAll(path); err != nil {
			return nil, err
		}
		var err error
		db, err = database.Create("ffldb", path, opts.Params.Net)
		if err != nil {
			return nil, err
		}
	}
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: opts.Params, Checkpoints: opts.Checkpoints,
		TimeSource: blockchain.NewMedianTime(), ResumeHandoff: true,
		CoinDir: opts.CoinDir, DefaultCoinDir: opts.DefaultCoinDir,
		CoinStoreForNew: opts.CoinStoreForNew, SpendFiles: opts.SpendFiles,
		NoSpendFiles: opts.NoSpendFiles, SpendFilesForNew: opts.SpendFilesForNew,
	})
	if err != nil {
		if opts.DB == nil {
			err = errors.Join(err, db.Close())
		}

		return nil, err
	}
	h := &headerChain{BlockChain: chain, db: db, owned: opts.DB == nil}
	h.file, err = os.OpenFile(filepath.Join(opts.Dir, "headers"),
		os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, errors.Join(err, h.Close())
	}

	var end int64
	buf, err := io.ReadAll(h.file)
	if err != nil {
		return nil, errors.Join(err, h.Close())
	}
	for len(buf) >= wire.MaxBlockHeaderPayload {
		var header wire.BlockHeader
		err := header.Deserialize(
			strings.NewReader(string(buf[:wire.MaxBlockHeaderPayload])),
		)
		if err == nil {
			_, err = chain.ProcessBlockHeader(
				&header, blockchain.BFNone, false,
			)
		}
		if err != nil {
			log.Infof("dropping stored headers: %v", err)
			break
		}
		buf = buf[wire.MaxBlockHeaderPayload:]
		end += wire.MaxBlockHeaderPayload
	}
	if err := h.file.Truncate(end); err != nil {
		return nil, errors.Join(err, h.Close())
	}
	if _, err := h.file.Seek(end, io.SeekStart); err != nil {
		return nil, errors.Join(err, h.Close())
	}

	return h, nil
}

// add validates and stores headers that aren't known yet.
func (h *headerChain) add(headers []*wire.BlockHeader) error {
	// The valid headers are stored with one write, even if others follow.
	var valid bytes.Buffer
	err := func() error {
		for _, header := range headers {
			hash := header.BlockHash()
			if _, err := h.HeaderHeightByHash(hash); err == nil {
				continue
			}
			_, err := h.ProcessBlockHeader(
				header, blockchain.BFNone, false,
			)
			if err != nil {
				return err
			}
			if err := header.Serialize(&valid); err != nil {
				return err
			}
		}

		return nil
	}()

	// A failed write must not look like the fault of the peer.
	if _, writeErr := h.file.Write(valid.Bytes()); writeErr != nil {
		return writeErr
	}

	return err
}

func (h *headerChain) Close() error {
	err := h.BlockChain.Close()
	if h.file != nil {
		err = errors.Join(err, h.file.Close())
	}
	if h.owned {
		err = errors.Join(err, h.db.Close())
	}

	return err
}

// download connects the pure core of blockfetch to the peers on one side and to
// the pipeline on the other.
type download struct {
	opts     *Config
	chain    *headerChain
	archive  deltasync.BlockStore
	pipeline *deltasync.Pipeline
	// from is the height that the sync goes on from, and tip the one that
	// it goes to.
	from, tip int32

	core   *blockfetch.Core
	events chan event

	// arrived holds the blocks that the core has not answered yet, at most
	// one from each peer.
	arrived map[arrival]event

	// queue holds the blocks that wait for a worker. The core bounds its
	// size.
	mu     sync.Mutex
	queue  []checkTask
	queued *sync.Cond
	closed bool

	// bad compares blocks that failed their check with the ones that didn't.
	bad badBlocks

	// speeds measures the peers for the log.
	speeds speeds

	received, receivedBytes, numPeers atomic.Int64
}

// event is an event of the core. An arrival comes with its block, and answered
// is closed when the peer may send another one.
type event struct {
	blockfetch.Event
	block    *btcutil.Block
	origin   origin
	answered chan struct{}
}

// arrival names a block that a peer has sent.
type arrival struct {
	peer   blockfetch.PeerID
	height int32
}

type checkTask struct {
	height int32
	size   int
	block  *btcutil.Block
	origin origin
}

func newDownload(opts *Config, chain *headerChain,
	archive deltasync.BlockStore, pipeline *deltasync.Pipeline,
	from, tip int32) *download {

	cfg := blockfetch.DefaultConfig()
	cfg.MaxBytes = opts.blockBuffer()
	if len(opts.Connect) == 0 {
		cfg.Crowd = opts.Peers
	}
	d := &download{
		opts: opts, chain: chain, archive: archive, pipeline: pipeline,
		from: from, tip: tip, core: blockfetch.New(cfg, from+1),
		events:  make(chan event, 1024),
		arrived: make(map[arrival]event),
		speeds:  speeds{since: time.Now()},
		bad: badBlocks{
			dir: opts.BadBlockDir, check: pipeline.CheckBlock,
		},
	}
	d.queued = sync.NewCond(&d.mu)
	d.progress()

	return d
}

// run feeds the pipeline with all blocks up to the tip.
func (d *download) run(ctx context.Context, pool *peerPool) error {
	ctx, cancel := context.WithCancel(ctx)

	var (
		stored []int32
		joined int32
	)
	for height := d.from + 1; height <= d.tip; height++ {
		hash, err := d.chain.HeaderHashByHeight(height)
		if err != nil {
			cancel()
			return err
		}
		if d.pipeline.Joined(height) {
			joined++
			d.core.MarkHave(height)
			continue
		}
		if d.archive.Has(height, hash) {
			stored = append(stored, height)
			d.core.MarkHave(height)
		}
	}
	d.received.Add(int64(joined))
	if len(stored) > 0 {
		log.Infof("%d blocks are stored already", len(stored))
	}

	// Stored blocks are checked just like new ones.
	var (
		wg     sync.WaitGroup
		next   atomic.Int64
		failed = make(chan error, 2*d.opts.Workers)
	)
	defer func() {
		cancel()
		wg.Wait()
	}()
	for range d.opts.Workers {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(stored) {
					return
				}
				if err := d.replay(stored[i]); err != nil {
					failed <- err
					return
				}
			}
		})
	}
	if pool == nil {
		if have := len(stored) + int(joined); have != int(d.tip-d.from) {
			cancel()
			return fmt.Errorf("only %d of %d blocks are stored",
				have, d.tip-d.from)
		}
		wg.Wait()
		select {
		case err := <-failed:
			return err
		default:
			return ctx.Err()
		}
	}

	for range d.opts.Workers {
		wg.Go(func() {
			if err := d.check(ctx); err != nil {
				failed <- err
			}
		})
	}
	defer d.closeQueue()

	// The events of the start are read below.
	go pool.start(d.events)
	err := d.step(pool, event{Event: blockfetch.Extended{Best: d.tip}})
	if err != nil {
		return err
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for !d.core.Done() {
		select {
		case e := <-d.events:
			if err := d.step(pool, e); err != nil {
				return err
			}
		case <-ticker.C:
			err := d.step(pool, event{Event: blockfetch.Tick{}})
			if err != nil {
				return err
			}
		case err := <-failed:
			return err
		case <-d.pipeline.Failed():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Checked blocks may still be on their way into the pipeline.
	pool.stop()
	d.closeQueue()
	go func() {
		for {
			select {
			case <-d.events:
			case <-d.pipeline.Failed():
				return
			}
		}
	}()
	wg.Wait()
	select {
	case err := <-failed:
		return err
	default:
	}
	log.Infof("all blocks are here")

	return nil
}

// step runs the core and carries out its effects.
func (d *download) step(pool *peerPool, e event) error {
	switch f := e.Event.(type) {
	case blockfetch.Arrived:
		d.arrived[arrival{f.Peer, f.Height}] = e
	case blockfetch.PeerUp:
		d.numPeers.Add(1)
	case blockfetch.PeerDown:
		d.numPeers.Add(-1)
	case blockfetch.Tick:
		if s := d.speeds.report(time.Now()); s != "" {
			log.Infof("%s. Blocks take up %d of %d MB", s,
				d.core.Buffered()>>20, d.opts.blockBuffer()>>20)
		}
	}
	for _, effect := range d.core.Step(time.Now(), e.Event) {
		switch f := effect.(type) {
		case blockfetch.Request:
			pool.request(f.Peer, f.Heights)

		case blockfetch.Check:
			a := d.answer(f.Peer, f.Height)
			size := a.Event.(blockfetch.Arrived).Size
			d.received.Add(1)
			raw, err := a.block.Bytes()
			if err != nil {
				return err
			}
			d.receivedBytes.Add(int64(len(raw)))
			d.speeds.add(f.Peer, len(raw))
			d.mu.Lock()
			d.queue = append(d.queue, checkTask{
				f.Height, size, a.block, a.origin,
			})
			d.mu.Unlock()
			d.queued.Signal()

		case blockfetch.Drop:
			d.answer(f.Peer, f.Height)

		case blockfetch.Disconnect:
			pool.disconnect(f.Peer, f.Reason)

		case blockfetch.Fail:
			return fmt.Errorf("the block at height %d is invalid",
				f.Height)
		}
	}

	return nil
}

// answer lets a peer send its next block, and returns the last one.
func (d *download) answer(peer blockfetch.PeerID, height int32) event {
	key := arrival{peer, height}
	e := d.arrived[key]
	delete(d.arrived, key)
	close(e.answered)

	return e
}

func (d *download) closeQueue() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.queued.Broadcast()
}

// check checks blocks from peers and passes them on.
func (d *download) check(ctx context.Context) error {
	send := func(e blockfetch.Event) {
		select {
		case d.events <- event{Event: e}:
		case <-ctx.Done():
		}
	}
	for {
		d.mu.Lock()
		for len(d.queue) == 0 && !d.closed {
			d.queued.Wait()
		}
		if len(d.queue) == 0 {
			d.mu.Unlock()
			return nil
		}
		task := d.queue[0]
		d.queue[0] = checkTask{}
		d.queue = d.queue[1:]
		d.mu.Unlock()

		task.block.SetHeight(task.height)
		err := d.pipeline.CheckBlock(task.height, task.block)
		if err != nil {
			d.bad.failed(task, err)
		} else {
			d.bad.passed(task)
		}
		outcome := blockfetch.Valid
		switch {
		case err != nil && deltasync.Committed(task.block):
			outcome = blockfetch.Invalid

		case err != nil:
			outcome = blockfetch.Altered
		}
		send(blockfetch.Checked{Height: task.height, Outcome: outcome})
		if err != nil {
			continue
		}
		err = d.pipeline.AddBlock(task.height, task.block)
		if err != nil {
			return err
		}
		send(blockfetch.Released{Size: task.size})
	}
}

// replay checks a stored block and passes it on.
func (d *download) replay(height int32) error {
	raw, err := d.archive.Get(height)
	if err != nil {
		return err
	}
	parsed, err := wire.ParseBlock(raw)
	if err != nil {
		return err
	}
	block := btcutil.NewBlockFromParsed(parsed)
	block.SetHeight(height)
	if err := d.pipeline.CheckBlock(height, block); err != nil {
		return fmt.Errorf("stored block at height %d: %w", height, err)
	}
	d.received.Add(1)
	d.receivedBytes.Add(int64(len(raw)))

	return d.pipeline.AddBlock(height, block)
}

// report logs the progress until the pipeline ends.
func (d *download) report(ctx context.Context, start time.Time) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			d.log(start)
			d.progress()
		case <-d.pipeline.Failed():
			return
		case <-ctx.Done():
			return
		}
	}
}

// progress passes the progress on.
func (d *download) progress() {
	if d.opts.Progress == nil {
		return
	}
	stats := d.pipeline.Stats()
	_, best := d.chain.BestHeader()
	d.opts.Progress(Progress{
		Headers: best, Tip: d.tip, Base: d.from,
		Blocks: stats.Joined, Checked: stats.Verified,
	})
}

func (d *download) log(start time.Time) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	stats := d.pipeline.Stats()
	elapsed := time.Since(start)
	megabytes := float64(d.receivedBytes.Load()) / 1e6
	log.Infof("%v: %d of %d blocks, %.0f MB, %.1f MB/s, %d peers, joined "+
		"%d, verified %d, heap %d MB, coins on disk %d MB", elapsed.Round(time.Second),
		d.received.Load(), d.tip-d.from, megabytes,
		megabytes/elapsed.Seconds(), d.numPeers.Load(), stats.Joined,
		stats.Verified, mem.HeapAlloc>>20, stats.Logged/1e6)
}
