// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// readSamples reads a file of heights and hex data.
func readSamples(t *testing.T, name string) map[int32][]byte {
	f, err := os.Open(filepath.Join("testdata", name))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()

	samples := make(map[int32][]byte)
	for lines := bufio.NewScanner(f); lines.Scan(); {
		var (
			height int32
			data   []byte
		)
		_, err := fmt.Sscanf(lines.Text(), "%d %x", &height, &data)
		require.NoError(t, err)
		samples[height] = data
	}

	return samples
}

// TestMainnetRepeatedCoinBases joins the four real mainnet blocks that hold the
// two pairs of repeated coinbases.
func TestMainnetRepeatedCoinBases(t *testing.T) {
	t.Parallel()
	real := make(map[int32]*btcutil.Block)
	for h, raw := range readSamples(t, "mainnet_repeated_coinbases.txt") {
		block, err := btcutil.NewBlockFromBytes(raw)
		require.NoError(t, err)
		require.NoError(t, blockchain.CheckBlockSanity(
			block, chaincfg.MainNetParams.PowLimit,
			blockchain.NewMedianTime(),
		))
		real[h] = block
	}
	for h, hash := range map[int32]string{
		91722: "00000000000271a2dc26e7667f8419f2e15416dc6955e5a6c6cdf3" +
			"f2574dd08e",
		91812: "00000000000af0aed4792b1acee3d966af36cf5def14935db8de83" +
			"d6f9306f2f",
		91842: "00000000000a4d0a398161ffc163c503763b1f4360639393e0e4c8" +
			"e300e0caec",
		91880: "00000000000743f190a18c5577a3c2d2a1f610ae9601ac046a3808" +
			"4ccb7cd721",
	} {
		require.Equal(t, hash, real[h].Hash().String())
	}
	id := func(h int32) chainhash.Hash {
		return *real[h].Transactions()[0].Hash()
	}
	require.Equal(t, id(91722), id(91880))
	require.Equal(t, id(91812), id(91842))

	// The blocks between them don't matter, so they create nothing here.
	const from, to = 91722, 91881
	blocks := make([]*btcutil.Block, to-from)
	for i := range blocks {
		blocks[i] = real[from+int32(i)]
		if blocks[i] == nil {
			blocks[i] = btcutil.NewBlock(&wire.MsgBlock{
				Transactions: []*wire.MsgTx{wire.NewMsgTx(1)},
			})
		}
	}
	overwritten := []int32{91722, 91812}
	skip := func(h int32) bool { return slices.Contains(overwritten, h) }
	noMatch := func([]coindelta.Match) error {
		t.Error("nothing is spent")
		return nil
	}

	// join merges the blocks from two ranges that meet at a height.
	join := func(at int32, skip func(int32) bool) (*coindelta.Delta,
		error) {

		left, err := coindelta.Build(
			coindelta.Salt{1, 2}, from, blocks[:at-from], skip,
			noMatch,
		)
		if err != nil {
			return nil, err
		}
		right, err := coindelta.Build(
			coindelta.Salt{1, 2}, at, blocks[at-from:], skip, noMatch,
		)
		if err != nil {
			return nil, err
		}

		return coindelta.Merge(left, right, noMatch, coindelta.Serial)
	}
	for _, at := range []int32{91723, 91800, 91830, 91842, 91880} {
		_, err := join(at, nil)
		require.ErrorIs(t, err, coindelta.ErrDuplicateCreate)

		d, err := join(at, skip)
		require.NoError(t, err)
		coins := make(map[chainhash.Hash]int32)
		require.NoError(t, d.ForEachCoin(func(op wire.OutPoint,
			c coindelta.Coin) error {

			// Two of the blocks have another transaction.
			if c.CoinBase {
				coins[op.Hash] = c.Height
			}
			return nil
		}))
		require.Equal(t, map[chainhash.Hash]int32{
			id(91842): 91842, id(91880): 91880,
		}, coins)
	}

	// The coinbase check has to leave out the same two.
	for _, skipped := range [][]int32{nil, {91722}, {91812}, overwritten} {
		c := newCoinBases(to-1, 227931, skipped)
		for h := int32(1); h < to; h++ {
			tx := wire.NewMsgTx(1)
			tx.AddTxIn(&wire.TxIn{SignatureScript: []byte{0}})
			tx.LockTime = uint32(h)
			coinBase := btcutil.NewTx(tx)
			if real[h] != nil {
				coinBase = real[h].Transactions()[0]
			}
			c.add(h, coinBase)
		}
		err := c.check(nil)
		if len(skipped) == 2 {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, ErrRepeatedCoinBase)
		}
	}
}

// TestMainnetFutureHeights checks the real mainnet coinbases from before BIP0034
// that start with the two lowest heights after it.
func TestMainnetFutureHeights(t *testing.T) {
	t.Parallel()
	coinBases := make(map[int32]*btcutil.Tx)
	for h, raw := range readSamples(t, "mainnet_future_heights.txt") {
		tx, err := btcutil.NewTxFromBytes(raw)
		require.NoError(t, err)
		coinBases[h] = tx
	}

	const bip34 = 227931
	for _, test := range []struct {
		tip   int32
		asked int
	}{
		{490896, 0}, {490897, 1}, {1983701, 1}, {1983702, 2},
	} {
		c := newCoinBases(test.tip, bip34, nil)
		c.add(176684, coinBases[176684])
		c.add(164384, coinBases[164384])
		c.add(490897, coinBases[490897])

		// A later run may have a higher tip.
		require.Equal(t, []claim{
			{176684, 490897}, {164384, 1983702},
		}, c.claims)

		// The other coinbases are not part of the sample.
		for h := range c.early {
			if c.early[h] == (chainhash.Hash{}) {
				binary.LittleEndian.PutUint32(c.early[h][:],
					uint32(h)+1)
			}
		}

		// The real block 490,897 has another coinbase than the one that
		// was prepared for it. Block 1,983,702 doesn't exist yet, and
		// this would be the attack.
		asked := 0
		err := c.check(func(h int32) (chainhash.Hash, error) {
			asked++
			if h == 1983702 {
				return *coinBases[164384].Hash(), nil
			}
			return *coinBases[h].Hash(), nil
		})
		require.Equal(t, test.asked, asked)
		if test.tip >= 1983702 {
			require.ErrorIs(t, err, ErrRepeatedCoinBase)
			require.ErrorContains(t, err, "164384 and 1983702")
		} else {
			require.NoError(t, err)
		}
	}
}

// TestSkippedClaim checks that a coinbase that was overwritten may start with the
// height of a later block, and be the same as the coinbase there.
func TestSkippedClaim(t *testing.T) {
	t.Parallel()
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(&wire.TxIn{SignatureScript: []byte{txscript.OP_5}})
	same := btcutil.NewTx(tx)
	late := func(h int32) (chainhash.Hash, error) {
		require.EqualValues(t, 5, h)
		return *same.Hash(), nil
	}

	for _, skipped := range [][]int32{nil, {4}} {
		c := newCoinBases(5, 5, skipped)
		for h := int32(1); h <= 3; h++ {
			other := wire.NewMsgTx(1)
			other.AddTxIn(&wire.TxIn{SignatureScript: []byte{0}})
			other.LockTime = uint32(h)
			c.add(h, btcutil.NewTx(other))
		}
		c.add(4, same)
		c.add(5, same)
		if skipped == nil {
			require.ErrorIs(t, c.check(late), ErrRepeatedCoinBase)
		} else {
			require.NoError(t, c.check(late))
		}
	}
}

// TestCoinBases compares the check with a search through all pairs.
func TestCoinBases(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		tip := rapid.Int32Range(1, 20).Draw(t, "tip")
		bip34 := rapid.Int32Range(0, tip+3).Draw(t, "bip34")
		skipped := rapid.SliceOfN(
			rapid.Int32Range(1, tip), 0, 2,
		).Draw(t, "skipped")

		ids := make(map[chainhash.Hash][]int32)
		txs := make(map[int32]*btcutil.Tx)
		heights := make([]int32, tip)
		for i := range heights {
			h := int32(i + 1)
			heights[i] = h

			// Early coinbases start with any height, and few have
			// something else to tell them apart.
			start, tag := h, uint32(0)
			if h < bip34 {
				start = rapid.Int32Range(1, tip+3).Draw(t, "start")
			}
			if rapid.IntRange(0, 4).Draw(t, "same") > 0 {
				tag = uint32(h)
			}
			script, err := txscript.NewScriptBuilder().
				AddInt64(int64(start)).Script()
			require.NoError(t, err)
			tx := wire.NewMsgTx(1)
			tx.AddTxIn(&wire.TxIn{SignatureScript: script})
			tx.LockTime = tag
			txs[h] = btcutil.NewTx(tx)
			if h >= bip34 || !slices.Contains(skipped, h) {
				id := *txs[h].Hash()
				ids[id] = append(ids[id], h)
			}
		}

		// Only early coinbases are ever skipped.
		skipped = slices.DeleteFunc(skipped, func(h int32) bool {
			return h >= bip34
		})
		c := newCoinBases(tip, bip34, skipped)
		order := rapid.Permutation(heights).Draw(t, "order")
		repeats := false

		// Now and then some later blocks are done with, and must not be
		// asked for again unless another early coinbase has claimed them
		// since.
		late := func(h int32) (chainhash.Hash, error) {
			require.GreaterOrEqual(t, h, bip34)
			return *txs[h].Hash(), nil
		}
		var err error
		for i, h := range order {
			c.add(h, txs[h])
			if err == nil && rapid.Bool().Draw(t, "settle") {
				done := func(h int32) bool {
					return slices.Contains(order[:i+1], h)
				}
				err = c.settle(done, late)
				for _, claim := range c.claims {
					require.True(t, err != nil ||
						!done(claim.claimed))
				}
			}
		}
		for _, same := range ids {
			repeats = repeats || len(same) > 1
		}
		if err == nil {
			err = c.check(late)
		}
		if repeats {
			require.ErrorIs(t, err, ErrRepeatedCoinBase)
		} else {
			require.NoError(t, err)
		}
	})
}

// TestMainnetStart validates the first blocks of mainnet with all scripts, in
// random order.
func TestMainnetStart(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../testdata/blk_0_to_14131.dat")
	require.NoError(t, err)

	var blocks []*wire.MsgBlock
	for binary.LittleEndian.Uint32(raw) == uint32(wire.MainNet) {
		size := binary.LittleEndian.Uint32(raw[4:])
		block := new(wire.MsgBlock)
		require.NoError(t, block.Deserialize(
			bytes.NewReader(raw[8:8+size]),
		))
		blocks = append(blocks, block)
		raw = raw[8+size:]
	}

	// The first one is the genesis block.
	blocks = blocks[1:]
	require.Greater(t, len(blocks), 14000)

	cfg := DefaultConfig()
	cfg.LeafWeight, cfg.SpillAt = 500, 5000
	result, err := validate(t, &chaincfg.MainNetParams, blocks, cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, result.UTXOs.Close()) }()
	require.EqualValues(t, len(blocks), result.Stats.Verified)

	sum, err := Summarize(result.UTXOs, 2)
	require.NoError(t, err)
	require.Equal(t, summarizeInOrder(blocks), sum)
}

// TestLateBIP34 runs chains through the pipeline on a network where BIP0034
// starts late, as on mainnet.
func TestLateBIP34(t *testing.T) {
	t.Parallel()
	params := chaincfg.RegressionNetParams
	params.BIP0034Height = 10
	params.BIP0034Hash = nil

	// script returns the start of a coinbase's input script.
	script := func(height int64, extra ...byte) []byte {
		s, err := txscript.NewScriptBuilder().AddInt64(height).
			AddData(append([]byte("btcd"), extra...)).Script()
		require.NoError(t, err)
		return s
	}

	// mine returns 20 blocks that hold only a coinbase. The function change
	// may alter some.
	mine := func(change func(height int32, tx *wire.MsgTx)) []*wire.MsgBlock {
		blocks := make([]*wire.MsgBlock, 20)
		prev := params.GenesisBlock.Header
		for i := range blocks {
			height := int32(i + 1)
			tx := wire.NewMsgTx(1)
			tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(
				&chainhash.Hash{}, wire.MaxPrevOutIndex,
			), script(int64(height)), nil))
			tx.AddTxOut(wire.NewTxOut(1, []byte{txscript.OP_TRUE}))
			change(height, tx)

			block := wire.NewMsgBlock(&wire.BlockHeader{
				Version:    4,
				PrevBlock:  prev.BlockHash(),
				MerkleRoot: tx.TxHash(),
				Timestamp:  prev.Timestamp.Add(time.Minute),
				Bits:       params.PowLimitBits,
			})
			require.NoError(t, block.AddTransaction(tx))
			for {
				hash := block.BlockHash()
				if blockchain.HashToBig(&hash).Cmp(
					params.PowLimit) <= 0 {

					break
				}
				block.Header.Nonce++
			}
			blocks[i], prev = block, block.Header
		}

		return blocks
	}
	unspendable := []byte{txscript.OP_RETURN}

	tests := []struct {
		name   string
		change func(height int32, tx *wire.MsgTx)
		want   []error
	}{{
		name:   "distinct",
		change: func(int32, *wire.MsgTx) {},
	}, {
		// Block 3 starts with height 15, but block 15 is different.
		name: "claimed",
		change: func(height int32, tx *wire.MsgTx) {
			if height == 3 {
				tx.TxIn[0].SignatureScript = script(15, 1)
			}
		},
	}, {
		// No output is overwritten, so only the check finds these.
		name: "early copy without outputs",
		change: func(height int32, tx *wire.MsgTx) {
			if height == 3 || height == 7 {
				tx.TxIn[0].SignatureScript = script(3)
				tx.TxOut[0].PkScript = unspendable
			}
		},
		want: []error{ErrRepeatedCoinBase},
	}, {
		name: "late copy without outputs",
		change: func(height int32, tx *wire.MsgTx) {
			if height == 3 || height == 15 {
				tx.TxIn[0].SignatureScript = script(15)
				tx.TxOut[0].PkScript = unspendable
			}
		},
		want: []error{ErrRepeatedCoinBase},
	}, {
		name: "copy at the first height of BIP0034",
		change: func(height int32, tx *wire.MsgTx) {
			if height == 3 || height == 10 {
				tx.TxIn[0].SignatureScript = script(10)
				tx.TxOut[0].PkScript = unspendable
			}
		},
		want: []error{ErrRepeatedCoinBase},
	}, {
		// The merges find these too, and usually first.
		name: "late copy",
		change: func(height int32, tx *wire.MsgTx) {
			if height == 3 {
				tx.TxIn[0].SignatureScript = script(15)
			}
		},
		want: []error{coindelta.ErrDuplicateCreate, ErrRepeatedCoinBase},
	}}
	cfg := DefaultConfig()
	cfg.Window, cfg.LeafWeight = 7, 3
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blocks := mine(test.change)
			result, err := validate(t, &params, blocks, cfg)
			if test.want != nil {
				require.Error(t, err)
				require.True(t, slices.ContainsFunc(test.want,
					func(want error) bool {
						return errors.Is(err, want)
					}), err)
				return
			}
			require.NoError(t, err)
			defer func() { _ = result.UTXOs.Close() }()
			sum, err := Summarize(result.UTXOs, 2)
			require.NoError(t, err)
			require.Equal(t, summarizeInOrder(blocks), sum)
		})
	}
}

// TestReleased checks which blocks a sync can do without.
func TestReleased(t *testing.T) {
	t.Parallel()
	m := &manifest{
		Rules: manifestRules{Window: 10}, Tip: 60,
		Deltas:  []coindelta.Range{{From: 0, To: 15}, {From: 21, To: 45}},
		Checked: []int32{0, 1, 2, 5},
	}
	released := func(bip34 int32) (heights []int32) {
		done := m.released(bip34)
		for h := int32(1); h <= m.Tip; h++ {
			if done(h) {
				heights = append(heights, h)
			}
		}
		return heights
	}
	span := func(from, to int32) (heights []int32) {
		for h := from; h < to; h++ {
			heights = append(heights, h)
		}
		return heights
	}
	all := append(span(1, 15), span(21, 31)...)
	require.Equal(t, all, released(0))
	require.Equal(t, all, released(15))

	// The coinbase of block 15 may claim any height from 16 on.
	require.Equal(t, span(1, 15), released(16))
	require.Equal(t, all, released(1000))
}
