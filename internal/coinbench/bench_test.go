// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinbench

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSortedCoins ensures that the coins to load are all different, in order,
// and the ones that the chain spends.
func TestSortedCoins(t *testing.T) {
	const n = 50_000
	values := make(map[string][]byte)
	var last []byte
	for key, value := range SortedCoins(n) {
		require.Negative(t, bytes.Compare(last, key))
		last = key
		values[string(key)] = value
	}
	require.Len(t, values, n)

	seen := make(map[uint64]bool)
	c := NewChain(n)
	for i := range uint64(n) {
		id := c.OldCoin(i)
		require.False(t, seen[id])
		seen[id] = true
		require.Equal(t, CoinValue(id), values[string(CoinKey(id))])
	}
}

// TestChain ensures that blocks only spend coins that exist, and only once.
func TestChain(t *testing.T) {
	const base, blocks = 1_000_000, 200
	c := NewChain(base)
	spent, unspent := make(map[uint64]bool), uint64(base)
	for range blocks {
		spends, creates := c.Block()
		require.Len(t, spends, spendsPerBlock)
		for _, id := range spends {
			require.Less(t, id, unspent)
			require.False(t, spent[id])
			spent[id] = true
		}
		for _, id := range creates {
			require.Equal(t, unspent, id)
			unspent++
		}
	}
}

// TestRunFFLDB runs a small benchmark, which checks all values that it reads.
func TestRunFFLDB(t *testing.T) {
	var out strings.Builder
	err := Run(Config{
		Dir: t.TempDir(), Open: OpenFFLDB, Coins: 100_000, Journals: 3,
		Lookups: 100, Blocks: 4, FlushEvery: 2, Readers: 2, Out: &out,
	})
	require.NoError(t, err)
	require.Contains(t, out.String(), "cold spent")
}
