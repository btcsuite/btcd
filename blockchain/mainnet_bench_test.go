// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// sampleEnv names a file with mainnet blocks for BenchmarkMainnetBlocks.
const sampleEnv = "BTCD_BLOCK_SAMPLE"

// sampleHeader precedes each block in a sample. After it come the block, and the
// coins that it spends in the format of bitcoind's rev files. MedianTime is that
// of the blocks before it.
type sampleHeader struct {
	Height, MedianTime  uint32
	BlockSize, UndoSize uint32
}

// readSample returns the blocks of a gzipped sample.
func readSample(r io.Reader) ([]*eraBlock, error) {
	z, err := gzip.NewReader(bufio.NewReader(r))
	if err != nil {
		return nil, err
	}
	var blocks []*eraBlock
	for {
		var h sampleHeader
		err := binary.Read(z, binary.LittleEndian, &h)
		if errors.Is(err, io.EOF) {
			return blocks, nil
		}
		if err != nil {
			return nil, err
		}
		raw := make([]byte, int(h.BlockSize)+int(h.UndoSize))
		if _, err := io.ReadFull(z, raw); err != nil {
			return nil, err
		}
		e, err := sampleBlock(h, raw[:h.BlockSize], raw[h.BlockSize:])
		if err != nil {
			return nil, fmt.Errorf("block %d: %w", h.Height, err)
		}
		blocks = append(blocks, e)
	}
}

func sampleBlock(h sampleHeader, raw, undo []byte) (*eraBlock, error) {
	block, err := btcutil.NewBlockFromBytes(raw)
	if err != nil {
		return nil, err
	}
	flags := eraFlags
	if h.Height < chaincfg.MainNetParams.
		Deployments[chaincfg.DeploymentTaproot].MinActivationHeight {

		flags &^= txscript.ScriptVerifyTaproot
	}
	parent := &blockNode{
		hash:   block.MsgBlock().Header.PrevBlock,
		height: int32(h.Height) - 1, timestamp: int64(h.MedianTime),
		workSum: new(big.Int),
	}
	e := &eraBlock{block: block, ctx: &BlockContext{
		node:   newBlockNode(&block.MsgBlock().Header, parent),
		params: &chaincfg.MainNetParams, scriptFlags: flags,
		runScripts: true, scripts: scriptMode{serial: true},
	}}
	e.ops, e.coins, err = readUndo(block, undo)

	return e, err
}

// readUndo returns the coins that a block spends from earlier ones.
func readUndo(block *btcutil.Block, undo []byte) ([]wire.OutPoint,
	[]*UtxoEntry, error) {

	inBlock := make(map[[32]byte]bool)
	for _, tx := range block.Transactions() {
		inBlock[*tx.Hash()] = true
	}
	count := func(want int) error {
		r := bytes.NewReader(undo)
		n, err := wire.ReadVarInt(r, 0)
		if err != nil {
			return err
		}
		if n != uint64(want) {
			return fmt.Errorf("%d in the undo data, not %d", n, want)
		}
		undo = undo[len(undo)-r.Len():]

		return nil
	}

	var (
		ops   []wire.OutPoint
		coins []*UtxoEntry
	)
	txs := block.Transactions()[1:]
	if err := count(len(txs)); err != nil {
		return nil, nil, err
	}
	for _, tx := range txs {
		if err := count(len(tx.MsgTx().TxIn)); err != nil {
			return nil, nil, err
		}
		for _, in := range tx.MsgTx().TxIn {
			// The code has the height and whether the coin is from
			// a coinbase. A byte that has no meaning any more
			// follows if the height isn't zero.
			code, n := deserializeVLQ(undo)
			if code > 1 {
				n++
			}
			if n >= len(undo) {
				return nil, nil, io.ErrUnexpectedEOF
			}
			undo = undo[n:]
			value, script, n, err := decodeCompressedTxOut(undo)
			if err != nil {
				return nil, nil, err
			}
			undo = undo[n:]
			if !inBlock[in.PreviousOutPoint.Hash] {
				ops = append(ops, in.PreviousOutPoint)
				coins = append(coins, NewUtxoEntry(
					wire.NewTxOut(int64(value), script),
					int32(code>>1), code&1 == 1,
				))
			}
		}
	}
	if len(undo) != 0 {
		return nil, nil, fmt.Errorf("%d bytes too many", len(undo))
	}

	return ops, coins, nil
}

// spentCoins returns the coins that the block spends, in the order of its inputs.
func (e *eraBlock) spentCoins() []SpentTxOut {
	view := e.view(unchanged)
	var spent []SpentTxOut
	for i, tx := range e.block.Transactions() {
		for _, in := range tx.MsgTx().TxIn {
			if i > 0 {
				coin := view.LookupEntry(in.PreviousOutPoint)
				spent = append(spent, coin.spentTxOut())
			}
		}
		view.AddTxOuts(tx, e.ctx.Height())
	}

	return spent
}

// checkFromBytes does what a sync does with a block and the coins that it spends:
// decode it, and run all checks.
func (e *eraBlock) checkFromBytes(spent []SpentTxOut) error {
	raw, err := e.block.Bytes()
	if err != nil {
		return err
	}
	parsed, err := wire.ParseBlock(raw)
	if err != nil {
		return err
	}
	block := btcutil.NewBlockFromParsed(parsed)
	block.SetHeight(e.ctx.Height())
	if err := e.ctx.CheckBlock(block, NewMedianTime()); err != nil {
		return err
	}

	return e.ctx.CheckSpent(block, spent)
}

// BenchmarkMainnetBlocks validates full mainnet blocks, including all scripts.
// Without a sample it uses the one block in testdata.
//
// The benchmarks under "block" check one block on one core. The one under "all"
// checks the whole sample, with a block on each core, like a sync does. Its
// core-µs/input times the inputs of a chain is the core time that a sync needs
// for these checks.
func BenchmarkMainnetBlocks(b *testing.B) {
	blocks := []*eraBlock{loadEraBlock(b, 866342, 1729333777, eraFlags)}
	if path := os.Getenv(sampleEnv); path != "" {
		f, err := os.Open(path)
		require.NoError(b, err)
		defer func() { _ = f.Close() }()
		blocks, err = readSample(f)
		require.NoError(b, err)
	}

	size := int64(0)
	spent := make([][]SpentTxOut, len(blocks))
	for i, e := range blocks {
		spent[i] = e.spentCoins()
		size += int64(e.block.MsgBlock().SerializeSize())
		b.Run(fmt.Sprintf("block/%d", e.ctx.Height()), func(b *testing.B) {
			b.SetBytes(int64(e.block.MsgBlock().SerializeSize()))
			inputs := 0
			for b.Loop() {
				require.NoError(b, e.checkFromBytes(spent[i]))
				inputs += len(spent[i])
			}
			b.ReportMetric(float64(b.Elapsed().Microseconds())/
				float64(inputs), "core-µs/input")
		})
	}

	b.Run("all", func(b *testing.B) {
		b.SetBytes(size)
		cores := runtime.GOMAXPROCS(0)
		var inputs, busy atomic.Int64
		for b.Loop() {
			var (
				next atomic.Int64
				wg   sync.WaitGroup
			)
			for range cores {
				wg.Go(func() {
					for {
						i := int(next.Add(1) - 1)
						if i >= len(blocks) {
							return
						}
						start := time.Now()
						err := blocks[i].checkFromBytes(spent[i])
						busy.Add(int64(time.Since(start)))
						if err != nil {
							b.Error(err)
						}
						inputs.Add(int64(len(spent[i])))
					}
				})
			}
			wg.Wait()
		}
		n := float64(inputs.Load())
		b.ReportMetric(float64(busy.Load())/1e3/n, "core-µs/input")
		b.ReportMetric(n/b.Elapsed().Seconds(), "inputs/s")
	})
}
