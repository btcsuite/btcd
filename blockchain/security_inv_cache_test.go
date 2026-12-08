package blockchain

import (
	"encoding/binary"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestInventoryMissesDoNotFillUtxoCache checks the lookup pattern used for
// transaction inventory against outpoints that do not exist in the database.
func TestInventoryMissesDoNotFillUtxoCache(t *testing.T) {
	chain, _, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)

	for i := uint32(0); i < 500; i++ {
		var hash chainhash.Hash
		binary.LittleEndian.PutUint32(hash[:], i+1)
		for index := uint32(0); index < 2; index++ {
			entry, err := chain.FetchUtxoEntry(wire.OutPoint{
				Hash: hash, Index: index,
			})
			require.NoError(t, err)
			require.Nil(t, entry)
		}
	}

	require.Zero(t, chain.utxoCache.cachedEntries.length())
}

// TestKnownInventoryDoesNotFillUtxoCache checks that inventory for confirmed
// transactions cannot fill the cache with existing outputs either.
func TestKnownInventoryDoesNotFillUtxoCache(t *testing.T) {
	chain, _, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)

	const count = 64
	outpoints := make([]wire.OutPoint, count)
	for i := range outpoints {
		outpoints[i] = outpointFromInt(i + 1)
		out := &wire.TxOut{Value: 1000, PkScript: getValidP2PKHScript()}
		require.NoError(t, chain.utxoCache.addTxOut(
			outpoints[i], out, false, 1,
		))
	}
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.Zero(t, chain.utxoCache.cachedEntries.length())

	for _, outpoint := range outpoints {
		entry, err := chain.FetchUtxoEntry(outpoint)
		require.NoError(t, err)
		require.NotNil(t, entry)
	}
	require.Zero(t, chain.utxoCache.cachedEntries.length())
}

// TestMapSliceBudgetExhaustion checks that entries beyond the estimated
// budget share one overflow map instead of making lookup cost grow per entry.
func TestMapSliceBudgetExhaustion(t *testing.T) {
	ms := mapSlice{
		maps:                []map[wire.OutPoint]*UtxoEntry{make(map[wire.OutPoint]*UtxoEntry, 1)},
		maxEntries:          []int{1},
		maxTotalMemoryUsage: 1,
	}
	const count = 10_000
	for i := uint32(0); i < count; i++ {
		ms.put(wire.OutPoint{Index: i}, nil, 0)
	}
	if got := len(ms.maps); got != 2 {
		t.Fatalf("map count after %d entries: got %d, want 2", count, got)
	}
	require.Equal(t, 0, ms.maxEntries[1])
	require.Equal(t, count, ms.length())
	for i := uint32(0); i < count; i++ {
		_, ok := ms.get(wire.OutPoint{Index: i})
		require.True(t, ok, "entry %d is missing", i)
	}
}

// TestConcurrentUtxoFetchAccounting checks that concurrent public reads of
// on-disk outputs do not race while filling the cache and its byte count.
func TestConcurrentUtxoFetchAccounting(t *testing.T) {
	chain, _, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)

	const count = 64
	outpoints := make([]wire.OutPoint, count)
	for i := range outpoints {
		outpoints[i] = outpointFromInt(i + 1)
		out := &wire.TxOut{Value: 1000, PkScript: getValidP2PKHScript()}
		require.NoError(t, chain.utxoCache.addTxOut(
			outpoints[i], out, false, 1,
		))
	}
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.Zero(t, chain.utxoCache.cachedEntries.length())

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan error, count)
	for _, outpoint := range outpoints {
		wg.Add(1)
		go func(op wire.OutPoint) {
			defer wg.Done()
			<-start
			tx := wire.NewMsgTx(wire.TxVersion)
			tx.AddTxIn(&wire.TxIn{PreviousOutPoint: op})
			tx.AddTxOut(&wire.TxOut{Value: 1})
			view, err := chain.FetchUtxoView(btcutil.NewTx(tx))
			var entry *UtxoEntry
			if err == nil {
				entry = view.LookupEntry(op)
			}
			if err == nil && entry == nil {
				err = AssertError("missing persisted output")
			}
			results <- err
		}(outpoint)
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	require.Equal(t, count, chain.utxoCache.cachedEntries.length())
}
