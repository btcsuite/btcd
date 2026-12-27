// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// collect returns a delta's coins.
func collect(t require.TestingT, d *Delta) map[wire.OutPoint]refCoin {
	coins := make(map[wire.OutPoint]refCoin)
	err := d.ForEachCoin(func(op wire.OutPoint, c Coin) error {
		coins[op] = refCoin{
			c.Value, c.Height, c.CoinBase, string(c.PkScript),
		}

		return nil
	})
	require.NoError(t, err)

	return coins
}

// pinAlways pins and unpins all deltas until the channel is closed. The pinned ones
// must be on disk and disjoint.
func pinAlways(e *Engine, stop <-chan struct{}) error {
	var last []*Delta
	for {
		pinned, err := e.PinAll()
		if err != nil {
			return err
		}
		for i, d := range pinned {
			again, err := e.cfg.Store.Open(d.Range())
			if err != nil {
				return err
			}
			if err := again.Close(); err != nil {
				return err
			}
			if i > 0 && pinned[i-1].To() > d.From() {
				return errors.New("pinned deltas overlap")
			}
		}
		if err := e.Unpin(last); err != nil {
			return err
		}
		last = pinned
		select {
		case <-stop:
			return e.Unpin(last)
		default:
		}
	}
}

// TestEngine checks the engine against sequential validation, with every merge
// in memory and with every merge on disk. It also checks that no file is left
// behind but that of the result.
func TestEngine(t *testing.T) {
	const (
		maturity = 3
		subsidy  = 1000
	)
	dir := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		blocks := drawChain(t, maturity, subsidy)
		utxos := make(map[wire.OutPoint]refCoin)
		var refErr error
		for h, block := range blocks {
			refErr = refConnect(
				utxos, int32(h), block, maturity, subsidy,
			)
			if refErr != nil {
				break
			}
		}

		spillAt := rapid.SampledFrom([]int{0, 20, 1 << 30}).
			Draw(t, "spillAt")
		ledger := NewLedger(0, len(blocks), maturity,
			func(int32) int64 { return subsidy })
		var matched sync.Map
		e := NewEngine(EngineConfig{
			Store: &Store{
				Dir: dir, Salt: testSalt, SpillAt: spillAt,
			},
			Workers: rapid.IntRange(1, 4).Draw(t, "workers"),
			Match: Each(func(m *Match) error {
				_, again := matched.LoadOrStore(m.Spender, true)
				require.False(t, again)

				return ledger.Record(m)
			}),
			ResolveRatio: rapid.SampledFrom([]int{0, 1, 8}).
				Draw(t, "ratio"),
		})

		// Checkpoints go on all the time, and each one has all blocks up to
		// then that the engine has built.
		pinsDone, stopPins := make(chan error, 1), make(chan struct{})
		if rapid.Bool().Draw(t, "pin") {
			go func() { pinsDone <- pinAlways(e, stopPins) }()
		} else {
			pinsDone <- nil
		}
		step := rapid.IntRange(1, 4).Draw(t, "step")
		order := rand.New(rand.NewSource(int64(step))).
			Perm((len(blocks) + step - 1) / step)
		idle := rapid.Bool().Draw(t, "idle")
		for _, i := range order {
			e.SetIdle(idle && i%3 != 0)
			from, to := i*step, min((i+1)*step, len(blocks))
			for h := from; h < to; h++ {
				err := ledger.AddBlock(int32(h), blocks[h])
				if err != nil {
					e.fail(err)
				}
			}
			if e.Add(int32(from), blocks[from:to]) != nil {
				break
			}
		}
		e.Seal(int32(len(blocks)))
		d, err := e.Wait()
		close(stopPins)
		require.NoError(t, <-pinsDone)
		require.Empty(t, e.pins)
		if err == nil {
			require.False(t, e.Busy())

			// The last pin may have written it.
			require.Empty(t, e.merged)
			d = e.deltas[d.Range()]
		}

		files, globErr := filepath.Glob(filepath.Join(dir, "*"))
		require.NoError(t, globErr)
		if err != nil {
			require.Error(t, refErr, "engine: %v", err)

			// The files that are left all open, for another engine.
			require.NoError(t, e.Close())
			for _, path := range files {
				f, err := os.Open(path)
				require.NoError(t, err)
				d, err := openDelta(f, path)
				require.NoError(t, err)
				require.NoError(t, e.cfg.Store.Remove(d))
			}
			return
		}
		require.Equal(t, refErr == nil, d.NumSpends() == 0)
		if refErr == nil {
			require.True(t, maps.Equal(utxos, collect(t, d)))
			require.EqualValues(t, len(blocks), ledger.Settled())
		}
		if d.OnDisk() {
			require.Len(t, files, 1)
			again, err := e.cfg.Store.Open(d.Range())
			require.NoError(t, err)
			require.True(t, maps.Equal(
				collect(t, d), collect(t, again),
			))
			require.NoError(t, again.Close())
		} else {
			require.Empty(t, files)
		}
		require.NoError(t, e.cfg.Store.Remove(d))
	})
}

// TestStoreCorruption flips every byte of a file in turn. Each flip must be
// noticed, when the file is opened or when it is read.
func TestStoreCorruption(t *testing.T) {
	store := &Store{Dir: t.TempDir(), Salt: testSalt}
	var txs []*wire.MsgTx
	for i := range uint32(20) {
		txs = append(txs, testTx(i, []wire.OutPoint{{Index: i}}, 5, 6))
	}
	d, err := Build(testSalt, 7, []*btcutil.Block{testBlock(txs...)}, nil,
		nil)
	require.NoError(t, err)
	onDisk, err := store.Write(d)
	require.NoError(t, err)
	require.Equal(t, collect(t, d), collect(t, onDisk))
	require.Equal(t, 40, onDisk.NumCreates())
	require.Equal(t, 19, onDisk.NumSpends())
	require.NoError(t, onDisk.Close())

	path := store.path(d.Range())
	good, err := os.ReadFile(path)
	require.NoError(t, err)
	check := func(data []byte) error {
		require.NoError(t, os.WriteFile(path, data, 0o600))
		d, err := store.Open(Range{7, 8})
		if err != nil {
			return err
		}
		defer func() { require.NoError(t, d.Close()) }()

		return cmp.Or(
			d.ForEachCoin(func(wire.OutPoint, Coin) error {
				return nil
			}),
			d.ForEachSpend(func(wire.OutPoint, Spender) error {
				return nil
			}),
		)
	}
	require.NoError(t, check(good))
	for i := range good {
		bad := append([]byte(nil), good...)
		bad[i] ^= 1 << (i % 8)
		require.ErrorIs(t, check(bad), ErrCorrupt, fmt.Sprint(i))
	}
	for _, n := range []int{0, 1, footerSize, len(good) - 1} {
		require.ErrorIs(t, check(good[:n]), ErrCorrupt)
	}
}

// TestResolve checks what Resolve reports and refuses.
func TestResolve(t *testing.T) {
	coin := func(id uint32) *wire.MsgTx { return testTx(id, nil, 5) }
	spendOf := func(id uint32, txs ...*wire.MsgTx) *wire.MsgTx {
		var ins []wire.OutPoint
		for _, tx := range txs {
			ins = append(ins, wire.OutPoint{Hash: tx.TxHash()})
		}
		return testTx(id, ins, 1)
	}
	build := func(h int32, txs ...*wire.MsgTx) *Delta {
		txs = append([]*wire.MsgTx{coin(1000 + uint32(h))}, txs...)
		d, err := Build(testSalt, h, []*btcutil.Block{testBlock(txs...)},
			nil, nil)
		require.NoError(t, err)
		return d
	}
	a, b := coin(1), coin(2)
	store := &Store{Salt: testSalt}
	resolve := func(d *Delta, prefix ...*Delta) ([]wire.OutPoint, error) {
		var found []wire.OutPoint
		err := store.Resolve(prefix, d, Each(func(m *Match) error {
			require.EqualValues(t, 5, m.Coin.Value)
			require.Equal(t, d.From(), m.Spender.Height)
			found = append(found, m.Outpoint)
			return nil
		}), Serial)
		return found, err
	}

	both := build(2, spendOf(3, a, b))
	found, err := resolve(both, build(0, a), build(1, b))
	require.NoError(t, err)
	require.ElementsMatch(t, []wire.OutPoint{
		{Hash: a.TxHash()}, {Hash: b.TxHash()},
	}, found)

	_, err = resolve(both, build(0, a), build(1))
	require.ErrorIs(t, err, ErrMissingCoin)
	_, err = resolve(both, build(0, a, b), build(1, b))
	require.ErrorIs(t, err, ErrDuplicateCreate)
	_, err = resolve(both, build(0, a, b))
	require.ErrorIs(t, err, ErrNotAdjacent)
	_, err = resolve(both, build(1, a, b))
	require.ErrorIs(t, err, ErrNotAdjacent)
}

// TestResolvePins checks that the ranges below one that is being resolved are
// kept until that is done, although they may be merged in the meantime.
func TestResolvePins(t *testing.T) {
	var (
		e        *Engine
		resolved = make(chan int, 2)
		first    = testTx(1, nil, 1, 2, 3, 4, 5, 6)
	)
	e = NewEngine(EngineConfig{
		Store:        &Store{Dir: t.TempDir(), Salt: testSalt},
		Workers:      2,
		ResolveRatio: 8,
		Match: func([]Match) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			resolved <- len(e.pins)

			return nil
		},
	})
	require.NoError(t, e.Add(0, []*btcutil.Block{testBlock(first)}))
	spender := testTx(3, []wire.OutPoint{{Hash: first.TxHash()}})
	require.NoError(t, e.Add(1, []*btcutil.Block{
		testBlock(testTx(2, nil), spender),
	}))

	// Without the seal, the two ranges are too different to be merged.
	require.Equal(t, 1, <-resolved)
	e.Seal(2)
	d, err := e.Wait()
	require.NoError(t, err)
	require.Empty(t, resolved)
	require.Equal(t, 5, d.NumCreates())
	require.Equal(t, 1, e.Stats().Resolves)
	require.Empty(t, e.pins)
	require.Empty(t, e.merged)
}

// TestEngineFailure checks that nobody waits for an engine that has failed.
func TestEngineFailure(t *testing.T) {
	t.Parallel()

	e := NewEngine(EngineConfig{
		Store: &Store{Dir: t.TempDir(), Salt: testSalt}, Workers: 1,
	})
	coin := []wire.OutPoint{{Index: 1}}
	require.NoError(t, e.Add(0, []*btcutil.Block{testBlock(
		testTx(1, nil), testTx(2, coin), testTx(3, coin),
	)}))
	_, err := e.Wait()
	require.ErrorIs(t, err, ErrDoubleSpend)
	require.False(t, e.Busy())
	require.ErrorIs(t, e.Add(1, []*btcutil.Block{testBlock(testTx(4, nil))}),
		ErrDoubleSpend)
	require.NoError(t, e.Close())
}
