// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestLedgerRules breaks every rule that the ledger checks, one at a time and
// by the smallest margin.
func TestLedgerRules(t *testing.T) {
	const (
		maturity = 100
		subsidy  = 50
		height   = 200
	)
	op := func(i uint32) wire.OutPoint { return wire.OutPoint{Index: i} }

	tests := []struct {
		name     string
		coins    []Coin
		out      int64
		coinBase int64
		err      error
	}{{
		name:     "exact",
		coins:    []Coin{{Value: 30}, {Value: 12}},
		out:      40,
		coinBase: subsidy + 2,
	}, {
		name:     "coinbase claims one too much",
		coins:    []Coin{{Value: 30}, {Value: 12}},
		out:      40,
		coinBase: subsidy + 3,
		err:      ErrBadCoinBaseValue,
	}, {
		// The coinbase claims less than it may, so only the check of
		// the transaction itself can catch this.
		name:     "transaction makes one satoshi",
		coins:    []Coin{{Value: 30}, {Value: 12}},
		out:      43,
		coinBase: 0,
		err:      ErrSpendTooHigh,
	}, {
		name:  "coinbase just mature",
		coins: []Coin{{CoinBase: true, Height: height - maturity}},
	}, {
		name:  "coinbase one block early",
		coins: []Coin{{CoinBase: true, Height: height - maturity + 1}},
		err:   ErrImmatureSpend,
	}, {
		name:  "largest coin",
		coins: []Coin{{Value: btcutil.MaxSatoshi}},
	}, {
		name:  "coin too large",
		coins: []Coin{{Value: btcutil.MaxSatoshi + 1}},
		err:   ErrBadValue,
	}, {
		name:  "negative coin",
		coins: []Coin{{Value: -1}},
		err:   ErrBadValue,
	}, {
		name:  "sum too large",
		coins: []Coin{{Value: btcutil.MaxSatoshi}, {Value: 1}},
		err:   ErrBadValue,
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var ins []wire.OutPoint
			for i := range test.coins {
				ins = append(ins, op(uint32(i)))
			}
			block := testBlock(
				testTx(1, nil, test.coinBase),
				testTx(2, ins, test.out),
			)
			ledger := NewLedger(height, 1, maturity,
				func(int32) int64 { return subsidy })
			require.NoError(t, ledger.AddBlock(height, block))

			// The last match is the one that must fail, or settle
			// the block.
			var err error
			for i, coin := range test.coins {
				require.NoError(t, err)
				require.Zero(t, ledger.Settled())
				err = ledger.Record(&Match{
					Outpoint: op(uint32(i)),
					Coin:     coin,
					Spender:  Spender{height, 1, uint32(i)},
				})
			}
			require.ErrorIs(t, err, test.err)
			if test.err == nil {
				require.EqualValues(t, 1, ledger.Settled())
			}
		})
	}
}

// TestBuildDoubleSpend checks that two spends of an output from before the
// range are caught at once, and not only by the merge that resolves the first.
func TestBuildDoubleSpend(t *testing.T) {
	old := []wire.OutPoint{{Index: 7}}
	blocks := []*btcutil.Block{
		testBlock(testTx(1, nil), testTx(2, old)),
		testBlock(testTx(3, nil), testTx(4, old)),
	}
	_, err := Build(testSalt, 5, blocks, nil, func([]Match) error {
		t.Fatal("nothing to match")
		return nil
	})
	require.ErrorIs(t, err, ErrDoubleSpend)
}

// TestBuildLeavesOut checks which outputs never enter the UTXO set. A script
// that doesn't parse can't be spent either, but Bitcoin Core counts its output.
func TestBuildLeavesOut(t *testing.T) {
	burn := testTx(1, nil, 1, 2, 3)
	burn.TxOut[0].PkScript = []byte{txscript.OP_RETURN}
	burn.TxOut[1].PkScript = []byte{txscript.OP_PUSHDATA1}
	burn.TxOut[2].PkScript = make([]byte, txscript.MaxScriptSize+1)
	d, err := Build(testSalt, 0, []*btcutil.Block{
		testBlock(testTx(2, nil, 1)), testBlock(burn),
	}, func(h int32) bool { return h == 0 }, nil)
	require.NoError(t, err)
	require.Equal(t, 1, d.NumCreates())
	_ = d.ForEachCoin(func(op wire.OutPoint, c Coin) error {
		require.Equal(t, wire.OutPoint{Hash: burn.TxHash(), Index: 1}, op)
		require.EqualValues(t, 1, c.Height)
		require.True(t, c.CoinBase)

		return nil
	})
}
