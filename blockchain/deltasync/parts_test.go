// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/blockchain/fullblocktests"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// TestAssembler checks that the leaves partition the chain for every order of
// arrival, and that none is lighter than the target without a reason.
func TestAssembler(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 60).Draw(t, "blocks")
		target := rapid.IntRange(1, 30).Draw(t, "target")
		heights := make([]int32, n)
		for i := range heights {
			heights[i] = int32(i + 1)
		}
		order := rapid.Permutation(heights).Draw(t, "order")
		flush := rapid.IntRange(0, 2*n).Draw(t, "flush")

		a := newAssembler(1, int32(n+1), target)
		covered := make(map[int32]bool)
		arrived := make(map[int32]bool)
		take := func(leaves []leaf) {
			for _, l := range leaves {
				require.Less(t, l.from, l.to)
				for h := l.from; h < l.to; h++ {
					require.True(t, arrived[h])
					require.False(t, covered[h])
					covered[h] = true
				}
			}
		}
		for i, h := range order {
			arrived[h] = true
			leaves := a.add(h, rapid.IntRange(1, 20).Draw(t, "w"))
			take(leaves)
			if i == flush {
				take(a.flush())
			}
		}
		require.Len(t, covered, n)
		require.Empty(t, a.runs)
		require.Empty(t, a.starts)
	})
}

// TestArchive checks that blocks survive a restart, and that a torn write takes
// nothing with it but itself.
func TestArchive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, err := OpenArchive(dir)
	require.NoError(t, err)
	blocks := map[int32][]byte{7: []byte("seven"), 2: {}, 5: []byte("five")}
	for _, height := range []int32{7, 2, 5} {
		require.NoError(t, a.Put(height, blocks[height]))
	}
	check := func(heights ...int32) {
		require.Equal(t, len(heights), a.Len())
		for _, height := range heights {
			got, err := a.Get(height)
			require.NoError(t, err)
			require.Equal(t, len(blocks[height]), len(got))
			require.Equal(t, string(blocks[height]), string(got))
		}
	}
	check(7, 2, 5)
	require.NoError(t, a.Close())

	a, err = OpenArchive(dir)
	require.NoError(t, err)
	check(7, 2, 5)
	require.NoError(t, a.Close())

	path := filepath.Join(dir, "00000.blocks")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(path, info.Size()-1))
	a, err = OpenArchive(dir)
	require.NoError(t, err)
	check(7, 2)
	five := blockHash(blocks[5])
	require.False(t, a.Has(5, &five))
	require.NoError(t, a.Put(5, blocks[5]))
	require.True(t, a.Has(5, &five))
	require.False(t, a.Has(7, &five))
	check(7, 2, 5)
	require.NoError(t, a.Close())

	// Nothing remains of an incomplete record that a shorter one replaces.
	require.NoError(t, os.Truncate(path, info.Size()-1))
	a, err = OpenArchive(dir)
	require.NoError(t, err)
	cut, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, info.Size()-recordHeader-int64(len("five")), cut.Size())
	require.NoError(t, a.Put(5, blocks[5]))
	require.NoError(t, a.Close())

	// A changed byte is noticed by a reader too.
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	a, err = OpenArchive(dir)
	require.NoError(t, err)
	raw[len(raw)-1] ^= 1
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	_, err = a.Get(5)
	require.ErrorIs(t, err, ErrCorrupt)
	_, err = a.Get(6)
	require.Error(t, err)
	require.NoError(t, a.Close())
}

// TestWindows checks that a window is complete exactly when all of its blocks
// and coins are there, and that it returns the coins in order.
func TestWindows(t *testing.T) {
	t.Parallel()
	var done []int
	w := newWindows(t.TempDir(), 1, 6, 3, func(i int) {
		done = append(done, i)
	})
	script := make([]byte, 20_000)
	add := func(created, spent int32, tx, input uint32) {
		require.NoError(t, w.match([]coindelta.Match{{
			Outpoint: wire.OutPoint{Index: input},
			Coin: coindelta.Coin{
				Value: int64(tx), Height: created,
				CoinBase: created == 1, PkScript: script,
			},
			Spender: coindelta.Spender{
				Height: spent, Tx: tx, Input: input,
			},
		}}))
	}
	w.addBlock(4, 0)
	w.addBlock(3, 3)
	w.addBlock(2, 2)
	add(1, 3, 2, 1)
	add(2, 3, 2, 0)
	add(1, 2, 1, 0)
	w.addBlock(1, 0)
	add(2, 2, 2, 0)
	require.Empty(t, done)
	add(2, 3, 1, 0)
	require.Equal(t, []int{0}, done)
	w.addBlock(5, 0)
	require.Equal(t, []int{0, 1}, done)

	// The blocks at heights 2 and 3 have as many inputs as were matched.
	blocks, err := w.take(0)
	require.NoError(t, err)
	require.Len(t, blocks, 3)
	require.Empty(t, blocks[0].at)
	want := func(tx int64, created int32) blockchain.SpentTxOut {
		return blockchain.SpentTxOut{
			Amount: tx, PkScript: script, Height: created,
			IsCoinBase: created == 1,
		}
	}
	coins, err := blocks[1].order(testTxs(1, 1, 1))
	require.NoError(t, err)
	require.Equal(t, []blockchain.SpentTxOut{want(1, 1), want(2, 2)}, coins)
	coins, err = blocks[2].order(testTxs(1, 1, 2))
	require.NoError(t, err)
	require.Equal(t, []blockchain.SpentTxOut{
		want(1, 2), want(2, 2), want(2, 1),
	}, coins)

	// Copies are fine if they are equal, but every input needs a coin.
	coins, err = (&blockCoins{
		blocks[2].log, slices.Concat(blocks[2].at, blocks[2].at),
	}).order(testTxs(1, 1, 2))
	require.NoError(t, err)
	require.Len(t, coins, 3)
	bad := &blockCoins{blocks[2].log, slices.Clone(blocks[2].at)}
	for _, txs := range [][]*wire.MsgTx{
		testTxs(1), testTxs(1, 1, 1), testTxs(1, 2, 2),
		testTxs(1, 1, 2, 1),
	} {
		_, err = bad.order(txs)
		require.ErrorIs(t, err, ErrCorrupt)
	}
	other := slices.Clone(bad.log[bad.at[0]:])
	other[matchHeader+100]++
	bad.at = append(bad.at, uint32(len(bad.log)))
	bad.log = append(bad.log, other...)
	_, err = bad.order(testTxs(1, 1, 2))
	require.ErrorIs(t, err, ErrCorrupt)

	require.Positive(t, w.logged.Load())
	require.NoError(t, w.drop(0))
	require.Zero(t, w.logged.Load())
	files, err := os.ReadDir(w.dir)
	require.NoError(t, err)
	require.Empty(t, files)
	w.close()
}

// TestCommitted alters a block in the ways that leave its hash alone.
func TestCommitted(t *testing.T) {
	t.Parallel()
	groups, err := fullblocktests.Generate(false)
	require.NoError(t, err)
	var good *wire.MsgBlock
	for _, group := range groups {
		for _, instance := range group {
			e, ok := instance.(fullblocktests.AcceptedBlock)
			if ok && len(e.Block.Transactions) > 1 {
				good = e.Block
			}
		}
	}
	committed := func(change func(*wire.MsgBlock)) bool {
		b := good.Copy()
		change(b)
		require.Equal(t, good.BlockHash(), b.BlockHash())

		return Committed(btcutil.NewBlock(b))
	}
	require.True(t, committed(func(*wire.MsgBlock) {}))
	for name, change := range map[string]func(*wire.MsgBlock){
		"empty": func(b *wire.MsgBlock) { b.Transactions = nil },
		"repeated": func(b *wire.MsgBlock) {
			b.Transactions = append(
				b.Transactions, b.Transactions[len(b.Transactions)-1],
			)
		},
		"other output": func(b *wire.MsgBlock) {
			b.Transactions[1].TxOut[0].Value++
		},
		"witness": func(b *wire.MsgBlock) {
			b.Transactions[1].TxIn[0].Witness = [][]byte{{1}}
		},
	} {
		require.False(t, committed(change), name)
	}
}

// TestWindowsBatch checks that a batch for many windows, in any order, gives each
// window its own coins.
func TestWindowsBatch(t *testing.T) {
	t.Parallel()
	var (
		done []int
		w    = newWindows(t.TempDir(), 1, 101, 7, func(i int) {
			done = append(done, i)
		})
		matches []coindelta.Match
		want    = make([]int, len(w.all))
		rng     = rand.New(rand.NewPCG(3, 4))
	)
	for h := int32(1); h < 101; h++ {
		inputs := rng.IntN(9)
		w.addBlock(h, inputs)
		for i := range inputs {
			created := h - int32(rng.IntN(2))
			want[w.index(h)]++
			matches = append(matches, coindelta.Match{
				Coin: coindelta.Coin{
					Height: created, Value: int64(h),
					PkScript: make([]byte, rng.IntN(9000)),
				},
				Spender: coindelta.Spender{
					Height: h, Tx: 1, Input: uint32(i),
				},
			})
		}
	}
	rng.Shuffle(len(matches), func(i, j int) {
		matches[i], matches[j] = matches[j], matches[i]
	})
	for len(matches) > 0 {
		n := min(1+rng.IntN(150), len(matches))
		require.NoError(t, w.match(matches[:n]))
		matches = matches[n:]
	}
	require.Len(t, done, len(w.all))
	for i := range w.all {
		blocks, err := w.take(i)
		require.NoError(t, err)
		lo, _ := w.bounds(i)
		got := 0
		for j, block := range blocks {
			coins, err := block.order(testTxs(1, len(block.at)))
			require.NoError(t, err)
			for _, c := range coins {
				require.EqualValues(t, lo+int32(j), c.Amount)
			}
			got += len(coins)
		}
		require.Equal(t, want[i], got)
	}
}

// testTxs returns transactions with the given numbers of inputs.
func testTxs(inputs ...int) []*wire.MsgTx {
	txs := make([]*wire.MsgTx, len(inputs))
	for i, n := range inputs {
		txs[i] = &wire.MsgTx{TxIn: make([]*wire.TxIn, n)}
	}

	return txs
}
