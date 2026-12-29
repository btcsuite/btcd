// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package deltasync validates a whole chain from blocks that arrive in any
// order, on every core at once.
//
// No step waits for the block before it. A block is checked on its own as soon
// as it arrives, and stored. Its inputs and outputs go into a coindelta.Engine,
// which finds out where every input's coin was created by merging ranges of
// blocks, and hands each match to the window of heights that the spending block
// belongs to. Once a window has all of its coins, its blocks go through the
// remaining checks, scripts included, again in any order.
//
// The outcome is the same as that of connecting the blocks one by one: either
// the UTXO set at the tip, or an error if any block is invalid. Before the end
// nothing is known to be valid, except relative to what is still missing.
//
// From time to time the pipeline writes a checkpoint, from which another one can
// go on after a crash. It names the deltas that are on disk and the windows that
// are checked. See manifest, and formal/tla/resume.
package deltasync

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// BlockStore stores the blocks of one chain by height. It is safe for concurrent
// use. An Archive is a BlockStore.
type BlockStore interface {
	// Has returns whether the block for a height is there and has the given
	// hash.
	Has(height int32, hash *chainhash.Hash) bool

	// Put stores the serialized block for a height.
	Put(height int32, block []byte) error

	// Get returns the serialized block for a height.
	Get(height int32) ([]byte, error)

	// Sync makes everything durable that was stored before the call.
	Sync() error
}

// Config configures a Pipeline.
type Config struct {
	// Chain has the headers up to the tip. Its best header chain must not
	// change below the tip while the pipeline runs.
	Chain *blockchain.BlockChain

	// Archive stores the blocks.
	Archive BlockStore

	// Dir is the directory for the pipeline's own files. Nothing else may be
	// in it. After a success, the caller deletes it when the result isn't
	// needed any more.
	Dir string

	// CheckpointEvery is how often to save the progress in Dir, so that a
	// later pipeline with the same Dir and Archive can go on from there. If
	// it is zero, nothing is saved or taken over.
	//
	// Before a checkpoint counts blocks as checked, Sync of the Archive is
	// called. It must also make durable what Verified has stored.
	CheckpointEvery time.Duration

	// Tip is the height of the last block.
	Tip int32

	// Base has the coins after a block of the chain, to validate only the
	// blocks above it. If it is nil, the pipeline starts after the genesis
	// block. It can't be used with Release, and Joined is then called with
	// what these blocks do to the coins, not with a whole set.
	Base Base

	// Workers is the number of cores to use.
	Workers int

	// SkipScripts trusts all scripts. Everything else is still checked.
	SkipScripts bool

	// AssumeValid is a block whose scripts, and those of its ancestors, are
	// trusted if it is in the best header chain, like with the option of
	// Bitcoin Core. Everything else is still checked. See TrustedTo.
	AssumeValid *chainhash.Hash

	// LeafWeight is the number of inputs and outputs from which on a range
	// of blocks becomes a delta. SpillAt is the number of entries from which
	// on a delta is kept on disk. Each doubling of it leaves out one of the
	// rounds in which the merges rewrite the files, for more memory.
	LeafWeight, SpillAt int

	// ResolveRatio bounds how often the coins of earlier blocks are read so
	// that the checks of later ones can start before the merges are done. While
	// no block is ready for its checks, they are read more often.
	// See coindelta.Planner.
	ResolveRatio int

	// Window is the number of heights whose coins are collected together.
	Window int32

	// step is set by tests. It is called before each step of a checkpoint,
	// with what is known of the new manifest.
	step func(name string, m *manifest)

	// Verified is called with every block that has passed all checks, and
	// the outputs it spends in the order of the inputs. The blocks come in
	// any order and from several goroutines at once. They are only valid if
	// Wait succeeds in the end. It may be nil.
	Verified func(*btcutil.Block, []blockchain.SpentTxOut) error

	// Restored is called by New for each block that an earlier pipeline has
	// already checked, instead of Verified, with its number of transactions.
	// It may be nil.
	Restored func(height int32, txs uint32) error

	// Release is called after each checkpoint, with a function that returns
	// whether the block at a height will not be read again, neither by this
	// pipeline nor by one that goes on from there. The Archive may delete
	// these blocks, and must have all others. It may be nil, and then all
	// blocks have to stay. It isn't called without CheckpointEvery.
	Release func(done func(height int32) bool) error

	// Joined is called once with the UTXO set after the last block, as soon
	// as every input is known to spend a coin. Scripts and other checks may
	// still be running. The context ends when one of them fails. It may be
	// nil.
	Joined func(context.Context, *coindelta.Delta) error

	// MaxPending is the number of bytes of blocks that may wait for a
	// neighbor before they become a delta that is too light.
	MaxPending int

	// MaxLogs is the number of bytes on disk for coins that wait for the
	// checks of their blocks. Above it, AddBlock waits while there are blocks
	// to check. So the size can still grow beyond that when there are none,
	// and there always are some in the end. Zero means no limit.
	MaxLogs int64

	// MaxUnchecked is like MaxLogs for the bytes of blocks that wait for
	// their checks. Together with Release it limits the size of the Archive.
	// Blocks from before the last checkpoint that this pipeline goes on from
	// don't count.
	MaxUnchecked int64
}

// DefaultConfig returns the settings that suit most machines.
func DefaultConfig() Config {
	return Config{
		LeafWeight:   60_000,
		SpillAt:      4_000_000,
		ResolveRatio: 8,
		Window:       256,
		MaxPending:   128 << 20,

		CheckpointEvery: time.Minute,
	}
}

// Stats is the progress of a pipeline.
type Stats struct {
	// Joined is the number of blocks that became part of a delta, and
	// Verified the number that passed all checks.
	Joined, Verified int64

	// VerifyTime is the time that all cores together spent on the checks
	// that need coins. It includes waiting for others at the end of a block
	// that several cores work on.
	VerifyTime time.Duration

	// Shares counts how often a core without a block of its own took a share
	// of another one's.
	Shares int64

	// Logged is the size of the coins on disk that wait for the checks of
	// their blocks, or for the checkpoint after these.
	Logged int64

	// Engine is what the merges did.
	Engine coindelta.EngineStats
}

// Pipeline validates one chain. See New.
type Pipeline struct {
	// first is the height of the first block to validate.
	first int32

	cfg     Config
	salt    coindelta.Salt
	rules   manifestRules
	engine  *coindelta.Engine
	windows *windows

	// restored is the checkpoint that the pipeline has started from, and
	// discarded why it didn't use the one that was there.
	restored  *manifest
	discarded error

	// checkpoints has what the saver needs. Only one goroutine uses it at a
	// time.
	checkpoints checkpoints

	// txs has the number of transactions of each block that was added, and
	// sizes the bytes. The sum of these is unchecked, until the blocks have
	// passed their checks.
	txs, sizes []uint32
	unchecked  atomic.Int64

	coinBases *coinBases

	// mu guards the blocks that wait for a neighbor.
	mu           sync.Mutex
	assembler    *assembler
	pending      map[int32]*btcutil.Block
	pendingBytes int

	// ready receives the windows that have all of their coins.
	ready  chan int
	blocks chan verifyTask
	wg     sync.WaitGroup

	// help receives shares of the work on large blocks. Only a verifier that
	// has no block receives from it. It is closed when verifiers, the number
	// of those that may still get a block, is zero.
	help      chan func()
	verifiers atomic.Int64

	joined, verified, verifyTime, shares atomic.Int64

	// newest is the greatest height that this pipeline has joined.
	newest atomic.Int32

	failOnce sync.Once
	failed   chan struct{}
	err      error
}

type verifyTask struct {
	height int32
	coins  blockCoins
}

// New starts a pipeline for the blocks from height 1 to the tip. It goes on from
// the last checkpoint of an earlier one if it can. Blocks for which Joined
// returns true must not be added then.
//
// The pipeline refuses a chain in which two transactions have the same ID, with
// ErrRepeatedCoinBase, except for the two known cases on mainnet. This is
// stricter than BIP0030, which allows it if all outputs of the first one are
// spent.
func New(cfg Config) (*Pipeline, error) {
	if _, best := cfg.Chain.BestHeader(); cfg.Tip < 1 || cfg.Tip > best {
		return nil, fmt.Errorf("no header chain to height %d", cfg.Tip)
	}

	if cfg.Base != nil {
		if err := checkBase(&cfg); err != nil {
			return nil, err
		}
	}

	// The best header may change while the pipeline runs, but not the rules.
	rules, err := newRules(&cfg)
	if err != nil {
		return nil, err
	}

	var discarded error
	if cfg.CheckpointEvery > 0 {
		m, err := findManifest(&cfg, rules)
		if err == nil && m != nil {
			var p *Pipeline
			p, err = newPipeline(cfg, rules, m)
			if err == nil {
				return p, nil
			}
		}
		if err != nil && Resumable(err) {
			return nil, err
		}
		discarded = err
	}
	if err := os.RemoveAll(cfg.Dir); err != nil {
		return nil, err
	}

	salt, err := newSalt(&cfg)
	if err != nil {
		return nil, err
	}
	p, err := newPipeline(cfg, rules, &manifest{Salt: salt})
	if err != nil {
		return nil, err
	}
	p.discarded = discarded

	return p, nil
}

// checkBase returns why the pipeline can't go on from the base.
func checkBase(cfg *Config) error {
	height := cfg.Base.Height()
	if height >= cfg.Tip {
		return fmt.Errorf("no blocks between the base at height %d "+
			"and the tip at %d", height, cfg.Tip)
	}
	if cfg.Release != nil {
		return errors.New("blocks can't be released with a base")
	}
	hash, err := cfg.Chain.HeaderHashByHeight(height)
	if err != nil {
		return err
	}
	if *hash != cfg.Base.Hash() {
		return fmt.Errorf("the base, block %v, is not in the chain",
			cfg.Base.Hash())
	}

	return nil
}

// newSalt returns the salt for the deltas of a new pipeline.
func newSalt(cfg *Config) (coindelta.Salt, error) {
	if cfg.Base != nil {
		return cfg.Base.Salt(), nil
	}

	// The salt keeps others from choosing which outpoints share a shard.
	var seed [16]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return coindelta.Salt{}, err
	}

	return coindelta.Salt{
		binary.LittleEndian.Uint64(seed[:]),
		binary.LittleEndian.Uint64(seed[8:]),
	}, nil
}

// newPipeline starts a pipeline from a manifest, which is empty but for the salt
// if there is nothing to go on from.
func newPipeline(cfg Config, rules manifestRules, m *manifest) (*Pipeline,
	error) {

	overwritten := cfg.Chain.OverwrittenCoinBases(cfg.Tip)
	first := int32(1)
	coinBases := newCoinBases(
		cfg.Tip, cfg.Chain.ChainParams().BIP0034Height, overwritten,
	)
	if cfg.Base != nil {
		// The coinbases of the base can only be compared with the new
		// ones by their coins, see checkNewCoinBase. The new ones are
		// compared with each other, as if all were from before BIP0034.
		first = cfg.Base.Height() + 1
		coinBases = newCoinBases(cfg.Tip, cfg.Tip+1, overwritten)
		coinBases.from = first
	}
	p := &Pipeline{
		first: first,
		cfg:   cfg,
		salt:  m.Salt, restored: m, rules: rules,
		txs:       make([]uint32, cfg.Tip+1),
		sizes:     make([]uint32, cfg.Tip+1),
		coinBases: coinBases,
		assembler: newAssembler(first, cfg.Tip+1, cfg.LeafWeight),
		pending:   make(map[int32]*btcutil.Block),
		blocks:    make(chan verifyTask),
		help:      make(chan func()),
		failed:    make(chan struct{}),
	}
	numWindows := int((cfg.Tip - first + cfg.Window) / cfg.Window)
	p.ready = make(chan int, numWindows)
	p.windows = newWindows(filepath.Join(cfg.Dir, "coins"), first, cfg.Tip+1,
		cfg.Window, func(i int) { p.ready <- i })
	store := &coindelta.Store{
		Dir: filepath.Join(cfg.Dir, "deltas"), Salt: m.Salt,
		SpillAt: cfg.SpillAt,
	}
	var built func(*coindelta.Delta) error
	if cfg.Base != nil {
		store.First, built = first, p.matchBase
	}
	for _, dir := range []string{p.windows.dir, store.Dir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	p.engine = coindelta.NewEngine(coindelta.EngineConfig{
		Store: store, Workers: cfg.Workers, Match: p.windows.match,

		ResolveRatio: cfg.ResolveRatio,
		Built:        built,

		// The coinbase of the genesis block can't be spent.
		SkipCoinBase: func(height int32) bool {
			return height == 0 ||
				slices.Contains(overwritten, height)
		},
	})
	complete, deltas, err := p.restore(store, m)
	if err != nil {
		for _, d := range deltas {
			err = errors.Join(err, d.Close())
		}
		p.windows.close()

		return nil, err
	}

	p.engine.Seal(cfg.Tip + 1)
	p.engine.Restore(deltas)
	p.checkpoints.pinned = deltas

	// The matches within the base are reported again, like all others of
	// the deltas that are there from the start.
	for i := 0; built != nil && i < len(deltas); i++ {
		if err := built(deltas[i]); err != nil {
			return nil, errors.Join(err, p.engine.Close())
		}
	}
	if cfg.Base == nil && !m.joined(0) {
		genesis := btcutil.NewBlock(cfg.Chain.ChainParams().GenesisBlock)
		if err := p.engine.Add(0, []*btcutil.Block{genesis}); err != nil {
			return nil, err
		}
	}
	for _, i := range complete {
		p.ready <- i
	}
	p.wg.Go(func() { p.dispatch(numWindows - len(m.Checked)) })
	p.verifiers.Store(int64(cfg.Workers))
	for range cfg.Workers {
		p.wg.Go(p.verify)
	}
	p.startCheckpoints()

	return p, nil
}

// CheckBlock performs the checks that need nothing but the block and the
// headers. An error doesn't say that the header chain is invalid, because the
// transactions may not be the ones that the block's author chose.
func (p *Pipeline) CheckBlock(height int32, block *btcutil.Block) error {
	ctx, err := p.cfg.Chain.BlockContext(height)
	if err != nil {
		return err
	}

	return ctx.CheckBlock(block, blockchain.NewMedianTime())
}

// Committed returns whether the header of a block commits to exactly these
// transactions and witnesses. If such a block is invalid, so is every chain
// that contains its header. Otherwise there may be another block with the same
// hash that is valid.
//
// If in doubt, the answer is false.
func Committed(block *btcutil.Block) bool {
	txs := block.Transactions()
	if len(txs) == 0 || !blockchain.IsCoinBase(txs[0]) {
		return false
	}
	seen := make(map[chainhash.Hash]bool, len(txs))
	for _, tx := range txs {
		// The merkle tree doesn't distinguish some lists that repeat
		// transactions from the original, nor two hashes from a
		// transaction of 64 bytes.
		if seen[*tx.Hash()] || tx.MsgTx().SerializeSizeStripped() == 64 {
			return false
		}
		seen[*tx.Hash()] = true
	}
	root := blockchain.CalcMerkleRoot(txs, false)

	return root == block.MsgBlock().Header.MerkleRoot &&
		blockchain.ValidateWitnessCommitment(block) == nil
}

// AddBlock takes a block that has passed CheckBlock. Every height above the base
// is added
// once, unless Joined returns true for it from the start, in any order and from
// any number of goroutines. The call returns when the pipeline has room for more
// blocks.
func (p *Pipeline) AddBlock(height int32, block *btcutil.Block) error {
	p.awaitChecks()
	inputs, outputs := 0, 0
	for i, tx := range block.MsgBlock().Transactions {
		if i > 0 {
			inputs += len(tx.TxIn)
		}
		outputs += len(tx.TxOut)
	}

	// This visits all inputs, so it must not happen under the lock.
	size := block.MsgBlock().SerializeSize()
	if !p.cfg.Archive.Has(height, block.Hash()) {
		raw, err := block.Bytes()
		if err != nil {
			return err
		}
		if err := p.cfg.Archive.Put(height, raw); err != nil {
			return err
		}
	}

	if p.cfg.Base != nil {
		err := p.checkNewCoinBase(height, block.Transactions()[0])
		if err != nil {
			p.fail(err)
			return err
		}
	}

	// A window without spends may be checked and saved as soon as it has all
	// of its blocks, so the rest comes first.
	p.coinBases.add(height, block.Transactions()[0])
	p.mu.Lock()
	p.txs[height] = uint32(len(block.Transactions()))
	p.sizes[height] = uint32(size)
	p.unchecked.Add(int64(p.sizes[height]))
	p.mu.Unlock()
	p.windows.addBlock(height, inputs)

	// Collect the blocks of all finished leaves under the lock, and wait
	// for a core outside of it.
	p.mu.Lock()
	p.pending[height] = block
	p.pendingBytes += size
	leaves := p.assembler.add(height, inputs+outputs)
	if p.pendingBytes > p.cfg.MaxPending {
		leaves = append(leaves, p.assembler.flush()...)
	}
	ranges := make([][]*btcutil.Block, len(leaves))
	for i, l := range leaves {
		for h := l.from; h < l.to; h++ {
			b := p.pending[h]
			delete(p.pending, h)
			p.pendingBytes -= int(p.sizes[h])
			ranges[i] = append(ranges[i], b)
		}
	}
	p.mu.Unlock()

	for i, l := range leaves {
		if err := p.engine.Add(l.from, ranges[i]); err != nil {
			p.fail(err)
			return err
		}
		p.joined.Add(int64(l.to - l.from))
		for old := p.newest.Load(); old < l.to-1 &&
			!p.newest.CompareAndSwap(old, l.to-1); {

			old = p.newest.Load()
		}
	}

	return nil
}

// awaitChecks waits while the logs or the blocks take too much space, as long as
// there is a window to check or the engine may still find the coins for one.
// Without that it would wait forever, since the next window may only get its last
// coins from the blocks to come.
func (p *Pipeline) awaitChecks() {
	over := func(size *atomic.Int64, limit int64) bool {
		return limit > 0 && size.Load() > limit
	}
	for (over(&p.windows.logged, p.cfg.MaxLogs) ||
		over(&p.unchecked, p.cfg.MaxUnchecked)) &&
		(len(p.ready) > 0 || p.engine.Busy()) {

		select {
		case <-time.After(20 * time.Millisecond):
		case <-p.failed:
			return
		}
	}
}

// dispatch hands out the blocks of complete windows. While it does that for one
// window, it reads the coins of the next, so that the verifiers don't have to wait
// for them. Their number is limited by the memory that takes.
func (p *Pipeline) dispatch(numWindows int) {
	defer close(p.blocks)
	var wg sync.WaitGroup
	defer wg.Wait()
	taken := make(chan takenWindow)
	wg.Go(func() {
		defer close(taken)
		p.takeWindows(numWindows, taken)
	})
	for w := range taken {
		for i, coins := range w.coins {
			select {
			case p.blocks <- verifyTask{w.from + int32(i), coins}:
			case <-p.failed:
				return
			}
		}
	}
}

// takenWindow has the coins of the blocks of a window, which starts at from.
type takenWindow struct {
	from  int32
	coins []blockCoins
}

// takeWindows reads the coins of complete windows, one ahead of what is needed.
func (p *Pipeline) takeWindows(numWindows int, taken chan<- takenWindow) {
	for range numWindows {
		i, ok := p.nextWindow()
		if !ok {
			return
		}
		coins, err := p.windows.take(i)
		if err != nil {
			p.fail(err)
			return
		}
		from, _ := p.windows.bounds(i)
		select {
		case taken <- takenWindow{from, coins}:
		case <-p.failed:
			return
		}
	}
}

// nextWindow waits for a complete window. It is false if the pipeline has failed.
func (p *Pipeline) nextWindow() (int, bool) {
	select {
	case i := <-p.ready:
		return i, true
	default:
	}

	// The cores will soon have nothing to check. That is only a loss if there are
	// scripts to run, because all other checks take little time.
	if !p.cfg.SkipScripts && p.newest.Load() > p.rules.trustedTo {
		p.engine.SetIdle(true)
		defer p.engine.SetIdle(false)
	}
	select {
	case i := <-p.ready:
		return i, true
	case <-p.failed:
		return 0, false
	}
}

// verify runs the checks that need coins. While it has no block, it helps with
// the scripts of others.
func (p *Pipeline) verify() {
	p.verifyBlocks()

	// There are no more blocks to start, but others may still be at work. The
	// last one to get here knows that nobody needs help any more.
	if p.verifiers.Add(-1) == 0 {
		close(p.help)
	}
	for work := range p.help {
		p.timed(work)
	}
}

// verifyBlocks returns when there are no more blocks, or after an error.
func (p *Pipeline) verifyBlocks() {
	for {
		select {
		case task, ok := <-p.blocks:
			if !ok {
				return
			}
			var err error
			p.timed(func() { err = p.verifyBlock(task) })
			if err != nil {
				p.fail(fmt.Errorf("block at height %d: %w",
					task.height, err))
				return
			}
			p.verified.Add(1)
			p.mu.Lock()
			p.unchecked.Add(-int64(p.sizes[task.height]))
			p.mu.Unlock()
			if err := p.blockChecked(task.height); err != nil {
				p.fail(err)
				return
			}

		case work := <-p.help:
			p.timed(work)
		}
	}
}

// timed counts the time that a function takes as that of the checks.
func (p *Pipeline) timed(work func()) {
	start := time.Now()
	work()
	p.verifyTime.Add(int64(time.Since(start)))
}

// offer hands a share of the work on a block to a verifier that has nothing to
// do, if there is one at this moment.
func (p *Pipeline) offer(work func()) bool {
	select {
	case p.help <- work:
		p.shares.Add(1)
		return true
	default:
		return false
	}
}

// block reads a block from the archive.
func (p *Pipeline) block(height int32) (*btcutil.Block, error) {
	raw, err := p.cfg.Archive.Get(height)
	if err != nil {
		return nil, err
	}
	parsed, err := wire.ParseBlock(raw)
	if err != nil {
		return nil, err
	}
	block := btcutil.NewBlockFromParsed(parsed)
	block.SetHeight(height)

	return block, nil
}

// coinBaseID returns the ID of the coinbase of a block that was added.
func (p *Pipeline) coinBaseID(height int32) (chainhash.Hash, error) {
	block, err := p.block(height)
	if err != nil {
		return chainhash.Hash{}, err
	}

	return *block.Transactions()[0].Hash(), nil
}

func (p *Pipeline) verifyBlock(task verifyTask) error {
	block, err := p.block(task.height)
	if err != nil {
		return err
	}
	ctx, err := p.cfg.Chain.BlockContext(task.height)
	if err != nil {
		return err
	}
	if p.cfg.SkipScripts || task.height <= p.rules.trustedTo {
		ctx.SkipScripts()
	}
	ctx.ShareScripts(p.offer)

	spent, err := task.coins.order(block.MsgBlock().Transactions)
	if err != nil {
		return err
	}
	if err := ctx.CheckSpent(block, spent); err != nil {
		return err
	}
	if p.cfg.Verified == nil {
		return nil
	}

	return p.cfg.Verified(block, spent)
}

// Result is the state after the last block.
type Result struct {
	// UTXOs holds every unspent output, or with a Base the unspent outputs of
	// the blocks above it and the spends of its coins. It must be closed.
	UTXOs *coindelta.Delta

	Stats Stats
}

// Wait returns the outcome when all blocks have been added and checked, or the
// first error.
func (p *Pipeline) Wait() (*Result, error) {
	// An error of the engine must stop the verifiers and the other way
	// around.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-p.failed
		p.engine.Stop()
	}()

	utxos, err := p.engine.Wait()
	if err == nil && p.cfg.Base != nil {
		err = p.checkBaseSpends(utxos)
	} else if err == nil && utxos.NumSpends() > 0 {
		err = utxos.ForEachSpend(func(op wire.OutPoint,
			by coindelta.Spender) error {

			return fmt.Errorf("block at height %d: input %d of "+
				"transaction %d spends %v, which was never "+
				"created", by.Height, by.Input, by.Tx, op)
		})
	}
	if err == nil {
		// The engine is done, so it has seen every block.
		err = p.coinBases.check(p.coinBaseID)
	}
	if err == nil && p.cfg.Joined != nil {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			select {
			case <-p.failed:
				cancel()
			case <-ctx.Done():
			}
		}()
		err = p.cfg.Joined(ctx, utxos)
		cancel()
	}
	if err != nil {
		p.fail(err)
	}
	p.wg.Wait()

	// Let the other goroutines finish. The engine is done, so stopping it
	// changes nothing.
	p.failOnce.Do(func() { close(p.failed) })
	<-stopped
	p.checkpoints.wg.Wait()

	return p.end(utxos)
}

// end saves the final state, or cleans up, when nothing is running any more.
func (p *Pipeline) end(utxos *coindelta.Delta) (*Result, error) {
	err := p.err
	save := p.cfg.CheckpointEvery > 0 &&
		(err == nil || errors.Is(err, coindelta.ErrStopped))
	if save {
		if saveErr := p.checkpoint(); saveErr != nil {
			err = errors.Join(err, saveErr)
		}
	}
	p.windows.close()
	if err == nil {
		return &Result{UTXOs: utxos, Stats: p.Stats()}, nil
	}

	err = errors.Join(err, p.engine.Close())
	if utxos != nil {
		_ = utxos.Close()
	}
	if p.cfg.CheckpointEvery == 0 || !Resumable(err) {
		err = errors.Join(err, os.RemoveAll(p.cfg.Dir))
	}

	return nil, err
}

// Stop ends the pipeline early. Wait returns ErrStopped, after a last checkpoint.
func (p *Pipeline) Stop() { p.fail(coindelta.ErrStopped) }

// Failed is closed by the first error, and at the end.
func (p *Pipeline) Failed() <-chan struct{} { return p.failed }

func (p *Pipeline) fail(err error) {
	p.failOnce.Do(func() {
		p.err = err
		close(p.failed)
	})
}

// Stats returns the progress so far.
func (p *Pipeline) Stats() Stats {
	return Stats{
		Joined:     p.joined.Load(),
		Verified:   p.verified.Load(),
		VerifyTime: time.Duration(p.verifyTime.Load()),
		Shares:     p.shares.Load(),
		Logged:     p.windows.logged.Load(),
		Engine:     p.engine.Stats(),
	}
}

// Summary describes a UTXO set the way gettxoutsetinfo of Bitcoin Core does.
type Summary struct {
	Coins  int64
	Amount int64
	MuHash chainhash.Hash
}

// Summarize computes the summary of a UTXO set on the given number of cores.
func Summarize(utxos *coindelta.Delta, workers int) (*Summary, error) {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		next  atomic.Int32
		sum   Summary
		total = NewMuHash()
		errs  []error
	)
	for range workers {
		wg.Go(func() {
			var coins, amount int64
			hash := NewMuHash()
			var err error
			for err == nil {
				i := int(next.Add(1) - 1)
				if i >= coindelta.NumShards {
					break
				}
				err = utxos.ForEachCoinIn(i, func(
					op wire.OutPoint,
					c coindelta.Coin) error {

					coins++
					amount += c.Value
					hash.Add(op, &c)
					return nil
				})
			}

			mu.Lock()
			defer mu.Unlock()
			sum.Coins += coins
			sum.Amount += amount
			total.Combine(hash)
			errs = append(errs, err)
		})
	}
	wg.Wait()
	sum.MuHash = total.Sum()

	return &sum, errors.Join(errs...)
}
