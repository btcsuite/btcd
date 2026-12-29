// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"encoding/binary"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// testOutpoint returns the outpoint of a number.
func testOutpoint(i int) wire.OutPoint {
	return wire.OutPoint{
		Hash:  chainhash.HashH(binary.LittleEndian.AppendUint32(nil, uint32(i))),
		Index: uint32(i) % 300,
	}
}

// testCoin returns the coin of a number.
func testCoin(i int) Coin {
	return Coin{
		Value: int64(i) * 12345, Height: int32(i), CoinBase: i%3 == 0,
		PkScript: slices.Repeat([]byte{byte(i)}, i%200),
	}
}

func testSpender(i int) Spender {
	return Spender{Height: int32(i), Tx: uint32(i) * 7, Input: uint32(i % 3)}
}

// testDelta returns a delta with the given creates and spends, which are all in its
// first shard.
func testDelta(from, to int32, creates, spends []int) *Delta {
	d := &Delta{from: from, to: to, salt: testSalt}
	fill := func(s *section, list []int, add func([]byte, int) []byte) {
		list = slices.Clone(list)
		slices.SortFunc(list, func(i, j int) int {
			a, b := testOutpoint(i), testOutpoint(j)
			if testSalt.Hash(&a) < testSalt.Hash(&b) {
				return -1
			}
			return 1
		})
		for _, i := range list {
			s.data = add(s.data, i)
		}
		s.count = len(list)
	}
	fill(&d.shards[0].creates, creates, func(b []byte, i int) []byte {
		op, coin := testOutpoint(i), testCoin(i)
		return appendCreate(b, &op, &coin)
	})
	fill(&d.shards[0].spends, spends, func(b []byte, i int) []byte {
		op, by := testOutpoint(i), testSpender(i)
		return appendSpend(b, &op, &by)
	})
	d.count()

	return d
}

// span returns the numbers from a to b-1.
func span(a, b int) []int {
	var list []int
	for ; a < b; a++ {
		list = append(list, a)
	}

	return list
}

// TestManyBlocks merges and resolves lists that take many blocks of a file each. The
// result must be the same as that in memory, and the scripts of the matches must not be
// those of a later block.
func TestManyBlocks(t *testing.T) {
	t.Parallel()

	const n = 20_000
	left := testDelta(0, 1, span(0, 2*n), nil)
	middle := testDelta(1, 2, span(2*n, 3*n), nil)
	right := testDelta(2, 3, span(3*n, 4*n), span(n, 3*n))
	store := &Store{Dir: t.TempDir(), Salt: testSalt}
	var files []*Delta
	for _, d := range []*Delta{left, middle, right} {
		file, err := store.Write(d)
		require.NoError(t, err)
		require.NoError(t, file.Close())
		file, err = store.Open(d.Range())
		require.NoError(t, err)
		files = append(files, file)
		require.Equal(t, d.NumSpends(), file.NumSpends())
		require.Greater(t, file.file.shards[0].creates.length,
			int64(10*blockSize))
	}

	matched := make(map[int]bool)
	match := Each(func(m *Match) error {
		i := int(m.Spender.Height)
		require.False(t, matched[i])
		matched[i] = true
		require.Equal(t, Match{testOutpoint(i), testCoin(i), testSpender(i)}, *m)

		return nil
	})
	require.NoError(t, store.Resolve(files[:2], files[2], match, Serial))
	require.Len(t, matched, 2*n)

	clear(matched)
	both, err := store.Merge(files[0], files[1], match, Serial)
	require.NoError(t, err)
	require.Empty(t, matched)
	require.Equal(t, 3*n, both.NumCreates())
	all, err := store.Merge(both, files[2], match, Serial)
	require.NoError(t, err)
	require.Len(t, matched, 2*n)
	require.Zero(t, all.NumSpends())
	require.NoError(t, all.Close())
	all, err = store.Open(Range{0, 3})
	require.NoError(t, err)

	want := make(map[wire.OutPoint]refCoin)
	for _, i := range append(span(0, n), span(3*n, 4*n)...) {
		c := testCoin(i)
		want[testOutpoint(i)] = refCoin{
			c.Value, c.Height, c.CoinBase, string(c.PkScript),
		}
	}
	require.Equal(t, want, collect(t, all))
}

// TestEntryLimits checks that the largest and the smallest numbers survive.
func TestEntryLimits(t *testing.T) {
	t.Parallel()

	for _, coin := range []Coin{
		{PkScript: []byte{}},
		{Value: math.MaxInt64, Height: math.MaxInt32, CoinBase: true,
			PkScript: make([]byte, 10_000)},
	} {
		op := wire.OutPoint{Index: math.MaxUint32}
		data := appendCreate(nil, &op, &coin)
		var r reader
		r.openMemory(testSalt, &section{data, 1})
		require.True(t, r.ok)
		require.Equal(t, op, r.outpoint())
		require.Equal(t, testSalt.Hash(&op), r.hash)
		var got Coin
		require.NoError(t, r.coin(&got))
		require.Equal(t, coin, got)
		r.next()
		require.False(t, r.ok)
		require.NoError(t, r.err)
	}
	for _, by := range []Spender{
		{}, {math.MaxInt32, math.MaxUint32, math.MaxUint32},
	} {
		var r reader
		r.openMemory(testSalt, &section{
			appendSpend(nil, &wire.OutPoint{}, &by), 1,
		})
		var got Spender
		require.NoError(t, r.spender(&got))
		require.Equal(t, by, got)
	}
}

// readAll goes over a list and decodes everything in it.
func readAll(r *reader, creates bool) error {
	for ; r.ok; r.next() {
		var err error
		if creates {
			err = r.coin(new(Coin))
		} else {
			err = r.spender(new(Spender))
		}
		if err != nil {
			return err
		}
	}

	return r.err
}

// TestTruncated checks that a list that ends early or has a wrong length is an error,
// even where a checksum would not have noticed.
func TestTruncated(t *testing.T) {
	t.Parallel()

	d := testDelta(0, 1, span(300, 303), span(300, 303))
	for i, s := range []*section{&d.shards[0].creates, &d.shards[0].spends} {
		read := func(s section) error {
			var r reader
			r.openMemory(testSalt, &s)

			return readAll(&r, i == 0)
		}
		require.NoError(t, read(*s))
		for n := range s.data {
			require.ErrorIs(t, read(section{s.data[:n:n], 3}), ErrCorrupt)
		}
		for _, count := range []int{0, 2, 4} {
			require.ErrorIs(t, read(section{s.data, count}), ErrCorrupt)
		}
	}
}

// TestBadBlocks checks what a reader says about blocks that don't fit the section.
func TestBadBlocks(t *testing.T) {
	t.Parallel()

	f, err := os.Create(filepath.Join(t.TempDir(), "blocks"))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()

	var w writer
	w.openFile(f, 5)
	d := testDelta(0, 1, span(0, 10), nil)
	var r reader
	for r.openMemory(testSalt, &d.shards[0].creates); r.ok; r.next() {
		require.NoError(t, w.add(r.entry()))
	}
	sec, err := w.inFile()
	require.NoError(t, err)
	read := func(sec fileSection) error {
		r.openFile(testSalt, f, &sec, nil)

		return readAll(&r, true)
	}
	require.NoError(t, read(sec))
	require.LessOrEqual(t, sec.length,
		fileRoom(int64(len(d.shards[0].creates.data))))

	for length := range sec.length {
		short := sec
		short.length = length
		require.ErrorIs(t, read(short), ErrCorrupt)
	}
	_, err = f.WriteAt(make([]byte, 100), sec.offset+sec.length)
	require.NoError(t, err)
	long := sec
	long.length += 100
	require.ErrorIs(t, read(long), ErrCorrupt)
}

// BenchmarkMerge merges the deltas of two ranges of blocks, in memory and on disk. Each
// transaction spends two outputs from up to all of the blocks before it.
func BenchmarkMerge(b *testing.B) {
	const numTxs = 20_000
	rng := rand.New(rand.NewSource(1))
	var coins []wire.OutPoint
	build := func(height int32) *Delta {
		txs := []*wire.MsgTx{testTx(uint32(height), nil, 1)}
		for i := range numTxs {
			var ins []wire.OutPoint
			for range min(2, len(coins)) {
				j := rng.Intn(len(coins))
				ins = append(ins, coins[j])
				coins[j] = coins[len(coins)-1]
				coins = coins[:len(coins)-1]
			}
			tx := testTx(uint32(height)*numTxs+uint32(i), ins, 1, 2)
			for j := range tx.TxOut {
				tx.TxOut[j].PkScript = make([]byte, 22)
			}
			txs = append(txs, tx)
		}
		for _, tx := range txs[1:] {
			hash := tx.TxHash()
			coins = append(coins, wire.OutPoint{Hash: hash},
				wire.OutPoint{Hash: hash, Index: 1})
		}
		blocks := []*btcutil.Block{testBlock(txs...)}
		if height == 1 {
			b.Run("build", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_, err := Build(testSalt, 1, blocks, nil, nil)
					require.NoError(b, err)
				}
			})
		}
		d, err := Build(testSalt, height, blocks, nil, nil)
		require.NoError(b, err)

		return d
	}
	left, right := build(0), build(1)
	store := &Store{Dir: b.TempDir(), Salt: testSalt}
	match := func([]Match) error { return nil }
	b.Run("memory", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err := Merge(left, right, match, Serial)
			require.NoError(b, err)
		}
	})
	left, err := store.Write(left)
	require.NoError(b, err)
	right, err = store.Write(right)
	require.NoError(b, err)
	b.Run("disk", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			d, err := store.Merge(left, right, match, Serial)
			require.NoError(b, err)
			require.NoError(b, store.Remove(d))
		}
	})
}
