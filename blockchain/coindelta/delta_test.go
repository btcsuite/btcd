// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

var testSalt = Salt{0x0123456789abcdef, 0xfedcba9876543210}

// testBlock wraps transactions in a block. The first is the coinbase.
func testBlock(txs ...*wire.MsgTx) *btcutil.Block {
	return btcutil.NewBlock(&wire.MsgBlock{Transactions: txs})
}

// testTx returns a transaction with the given inputs, and an output for every
// value. The lock time tells otherwise equal transactions apart.
func testTx(id uint32, ins []wire.OutPoint, values ...int64) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	tx.LockTime = id
	for i := range ins {
		tx.AddTxIn(wire.NewTxIn(&ins[i], nil, nil))
	}
	for i, value := range values {
		script := slices.Repeat([]byte{0x51}, int(id)%7+i)
		tx.AddTxOut(wire.NewTxOut(value, script))
	}

	return tx
}

// vectorTree is a node of the trees in vectors.txt.
type vectorTree struct {
	op          byte
	pos         int
	left, right *vectorTree
}

func parseTree(t *testing.T, s string) (*vectorTree, string) {
	if s[0] != '(' {
		end := 1
		for end < len(s) && s[end] >= '0' && s[end] <= '9' {
			end++
		}
		pos, err := strconv.Atoi(s[1:end])
		require.NoError(t, err)

		return &vectorTree{op: s[0], pos: pos}, s[end:]
	}

	left, rest := parseTree(t, s[1:])
	require.Equal(t, byte(' '), rest[0])
	right, rest := parseTree(t, rest[1:])
	require.Equal(t, byte(')'), rest[0])

	return &vectorTree{left: left, right: right}, rest[1:]
}

func (v *vectorTree) ops() []*vectorTree {
	if v.left == nil {
		return []*vectorTree{v}
	}

	return append(v.left.ops(), v.right.ops()...)
}

// vectorBlock is a block that performs one operation on the outpoint of the
// vectors. Its height is the position of the operation, so that coins and
// spenders have the numbers that the model gives them.
func vectorBlock(op byte) *btcutil.Block {
	contested := testTx(1, nil, 50)
	if op == 'c' {
		return testBlock(contested)
	}
	outpoint := wire.OutPoint{Hash: contested.TxHash()}

	return testBlock(testTx(2, nil), testTx(3, []wire.OutPoint{outpoint}))
}

// describe renders a result the way the model prints it.
func describe(d *Delta, matches []string, err error) string {
	switch {
	case errors.Is(err, ErrDoubleSpend):
		return "double-spend"
	case errors.Is(err, ErrDuplicateCreate):
		return "duplicate-create"
	case err != nil:
		return err.Error()
	}

	spend, create, joined := "-", "-", "-"
	_ = d.ForEachSpend(func(_ wire.OutPoint, by Spender) error {
		spend = strconv.Itoa(int(by.Height))
		return nil
	})
	_ = d.ForEachCoin(func(_ wire.OutPoint, c Coin) error {
		create = strconv.Itoa(int(c.Height))
		return nil
	})
	if len(matches) > 0 {
		slices.Sort(matches)
		joined = strings.Join(matches, ",")
	}

	return fmt.Sprintf("%s %s %s", spend, create, joined)
}

// sortMatches sorts the matches of a printed result. The model lists them in
// the order of the chain, and the Go code in the order of the merges.
func sortMatches(s string) string {
	i := strings.LastIndexByte(s, ' ')
	if i < 0 {
		return s
	}
	matches := strings.Split(s[i+1:], ",")
	slices.Sort(matches)

	return s[:i+1] + strings.Join(matches, ",")
}

// TestLeanVectors replays every vector that the Lean model prints: all chains
// of up to five operations on one outpoint, merged in every way, and also
// built in one go.
func TestLeanVectors(t *testing.T) {
	raw, err := os.ReadFile("../../formal/lean/coindelta/vectors.txt")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 550)

	var verdicts [2]int
	for _, line := range lines {
		fields := strings.Split(line, "|")
		require.Len(t, fields, 3)
		tree, rest := parseTree(t, fields[0])
		require.Empty(t, rest)

		var matches []string
		match := Each(func(m *Match) error {
			matches = append(matches, fmt.Sprintf(
				"%d:%d", m.Coin.Height, m.Spender.Height,
			))

			return nil
		})

		var eval func(v *vectorTree) (*Delta, error)
		eval = func(v *vectorTree) (*Delta, error) {
			if v.left == nil {
				return Build(testSalt, int32(v.pos),
					[]*btcutil.Block{vectorBlock(v.op)},
					nil, match)
			}
			left, err := eval(v.left)
			if err != nil {
				return nil, err
			}
			right, err := eval(v.right)
			if err != nil {
				return nil, err
			}

			return Merge(left, right, match, Serial)
		}
		d, err := eval(tree)
		require.Equal(t, sortMatches(fields[1]),
			describe(d, matches, err), line)

		// A build of the whole chain is sequential validation. It may
		// leave a spend to resolve, which the first block can't have.
		matches = nil
		var blocks []*btcutil.Block
		for _, op := range tree.ops() {
			blocks = append(blocks, vectorBlock(op.op))
		}
		d, err = Build(testSalt, 0, blocks, nil, match)
		got := "invalid"
		if err == nil && d.NumSpends() == 0 {
			got = "valid " + strings.Fields(
				describe(d, matches, nil),
			)[1]
			verdicts[0]++
		} else {
			verdicts[1]++
		}
		require.Equal(t, fields[2], got, line)
	}
	require.NotZero(t, verdicts[0])
	require.NotZero(t, verdicts[1])
}

// refCoin is a coin of the reference validator.
type refCoin struct {
	value    int64
	height   int32
	coinBase bool
	script   string
}

// refConnect is sequential validation with a map, the plainest way to write
// the rules down.
func refConnect(utxos map[wire.OutPoint]refCoin, height int32,
	block *btcutil.Block, maturity int32, subsidy int64) error {

	var fees int64
	for i, tx := range block.Transactions() {
		var in, out int64
		if i > 0 {
			for _, txIn := range tx.MsgTx().TxIn {
				op := txIn.PreviousOutPoint
				coin, ok := utxos[op]
				if !ok {
					return errors.New("missing output")
				}
				if coin.coinBase &&
					height-coin.height < maturity {

					return ErrImmatureSpend
				}
				in += coin.value
				delete(utxos, op)
			}
		}
		for j, txOut := range tx.MsgTx().TxOut {
			out += txOut.Value
			op := wire.OutPoint{Hash: *tx.Hash(), Index: uint32(j)}
			utxos[op] = refCoin{
				txOut.Value, height, i == 0,
				string(txOut.PkScript),
			}
		}
		if i > 0 {
			if in < out {
				return ErrSpendTooHigh
			}
			fees += in - out
		}
	}
	var claimed int64
	for _, txOut := range block.MsgBlock().Transactions[0].TxOut {
		claimed += txOut.Value
	}
	if claimed > subsidy+fees {
		return ErrBadCoinBaseValue
	}

	return nil
}

// drawChain draws a chain that is mostly valid. Each fault it may inject
// breaks one rule.
func drawChain(t *rapid.T, maturity int32, subsidy int64) []*btcutil.Block {
	type spendable struct {
		op       wire.OutPoint
		value    int64
		matureAt int32
	}
	var (
		live   []spendable
		dead   []wire.OutPoint
		blocks []*btcutil.Block
		id     uint32
	)
	numBlocks := rapid.IntRange(1, 24).Draw(t, "blocks")
	faultAt := rapid.IntRange(0, 3*numBlocks).Draw(t, "faultAt")
	for h := range int32(numBlocks) {
		fault := ""
		if int(h) == faultAt {
			fault = rapid.SampledFrom([]string{
				"double", "missing", "immature", "inflate",
				"coinbase", "future",
			}).Draw(t, "fault")
		}

		var (
			txs  []*wire.MsgTx
			fees int64
			next []spendable
		)
		numTxs := rapid.IntRange(0, 5).Draw(t, "txs")
		if fault != "" {
			numTxs++
		}
		for n := range numTxs {
			var (
				ins []wire.OutPoint
				in  int64
			)
			mature := func(s spendable) bool {
				return s.matureAt <= h
			}
			numIn := rapid.IntRange(1, 3).Draw(t, "ins")
			for range numIn {
				i := slices.IndexFunc(live, mature)
				if i < 0 {
					break
				}
				if len(live) > 1 {
					j := rapid.IntRange(
						0, len(live)-1,
					).Draw(t, "pick")
					if mature(live[j]) {
						i = j
					}
				}
				ins = append(ins, live[i].op)
				in += live[i].value
				dead = append(dead, live[i].op)
				live = slices.Delete(live, i, i+1)
			}
			id++
			out := in
			if n == numTxs-1 {
				switch fault {
				case "double":
					if len(dead) > 0 {
						ins = append(ins, dead[rapid.IntRange(
							0, len(dead)-1,
						).Draw(t, "dead")])
					}
				case "missing":
					ins = append(ins, wire.OutPoint{
						Index: id,
					})
				case "immature":
					for _, s := range live {
						if !mature(s) {
							ins = append(ins, s.op)
							break
						}
					}
				case "inflate":
					out++
				}
			}
			if len(ins) == 0 {
				continue
			}

			fee := rapid.Int64Range(0, max(in/4, 0)).Draw(t, "fee")
			if fault == "inflate" {
				fee = 0
			}
			fees += fee
			out -= fee
			tx := testTx(id, ins, out/2, out-out/2)
			txs = append(txs, tx)
			hash := tx.TxHash()
			for i, txOut := range tx.TxOut {
				live = append(live, spendable{
					wire.OutPoint{Hash: hash, Index: uint32(i)},
					txOut.Value, h,
				})
			}
		}

		// Spending a later transaction's output is a spend before the
		// create, in the same block.
		if fault == "future" && len(txs) > 1 {
			slices.Reverse(txs)
		}

		id++
		claim := subsidy + fees
		if fault == "coinbase" {
			claim++
		}
		coinBase := testTx(id, nil, claim)
		next = append(next, spendable{
			wire.OutPoint{Hash: coinBase.TxHash()}, claim,
			h + maturity,
		})
		live = append(live, next...)
		blocks = append(blocks, testBlock(
			append([]*wire.MsgTx{coinBase}, txs...)...,
		))
	}

	return blocks
}

// TestMatchesSequential checks that a chain that is cut into random ranges,
// which are built and merged in a random order, gets the verdict, the UTXO set
// and the spent coins of sequential validation.
func TestMatchesSequential(t *testing.T) {
	const (
		maturity = 3
		subsidy  = 1000
	)
	var valid, invalid int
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

		got, settled, err := drawMerge(t, blocks, maturity, subsidy)
		accepted := err == nil && got.NumSpends() == 0
		require.Equal(t, refErr == nil, accepted,
			"sequential: %v, delta: %v", refErr, err)
		if refErr != nil {
			invalid++
			return
		}
		valid++
		require.EqualValues(t, len(blocks), settled)

		coins := make(map[wire.OutPoint]refCoin)
		_ = got.ForEachCoin(func(op wire.OutPoint, c Coin) error {
			coins[op] = refCoin{
				c.Value, c.Height, c.CoinBase,
				string(c.PkScript),
			}

			return nil
		})
		require.True(t, maps.Equal(utxos, coins))
	})
	if !t.Failed() && (valid == 0 || invalid == 0) {
		t.Fatalf("%d valid and %d invalid chains", valid, invalid)
	}
}

// drawMerge validates a chain with deltas, in an order that rapid picks.
func drawMerge(t *rapid.T, blocks []*btcutil.Block, maturity int32,
	subsidy int64) (*Delta, int64, error) {

	ledger := NewLedger(0, len(blocks), maturity, func(int32) int64 {
		return subsidy
	})
	var ranges [][2]int
	for from := 0; from < len(blocks); {
		to := rapid.IntRange(from+1, min(from+5, len(blocks))).
			Draw(t, "to")
		ranges = append(ranges, [2]int{from, to})
		from = to
	}

	deltas := make([]*Delta, len(ranges))
	order := rapid.Permutation(slices.Collect(maps.Keys(
		maps.Collect(slices.All(ranges)),
	))).Draw(t, "order")
	for _, i := range order {
		from, to := ranges[i][0], ranges[i][1]
		for h := from; h < to; h++ {
			err := ledger.AddBlock(int32(h), blocks[h])
			if err != nil {
				return nil, 0, err
			}
		}
		d, err := Build(testSalt, int32(from), blocks[from:to], nil,
			Each(ledger.Record))
		if err != nil {
			return nil, 0, err
		}
		deltas[i] = d
	}
	for len(deltas) > 1 {
		i := rapid.IntRange(0, len(deltas)-2).Draw(t, "merge")
		d, err := Merge(
			deltas[i], deltas[i+1],
			Each(ledger.Record), goParallel,
		)
		if err != nil {
			return nil, 0, err
		}
		deltas[i] = d
		deltas = slices.Delete(deltas, i+1, i+2)
	}

	return deltas[0], ledger.Settled(), nil
}

// goParallel runs every task on a goroutine of its own.
func goParallel(n int, task func(int) error) error {
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() { errs[i] = task(i) })
	}
	wg.Wait()

	return errors.Join(errs...)
}

// TestMergeNotAdjacent checks that ranges only merge with their neighbor.
func TestMergeNotAdjacent(t *testing.T) {
	match := func([]Match) error { return nil }
	build := func(from int32) *Delta {
		d, err := Build(testSalt, from, []*btcutil.Block{
			testBlock(testTx(uint32(from), nil, 1)),
		}, nil, match)
		require.NoError(t, err)

		return d
	}
	_, err := Merge(build(0), build(2), match, Serial)
	require.ErrorIs(t, err, ErrNotAdjacent)
	_, err = Merge(build(1), build(0), match, Serial)
	require.ErrorIs(t, err, ErrNotAdjacent)
	_, err = Merge(build(0), build(1), match, Serial)
	require.NoError(t, err)
}
