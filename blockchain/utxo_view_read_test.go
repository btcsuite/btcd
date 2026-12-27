package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestTransactionViewSeesDirtyState checks unflushed spends and outputs against stale disk state.
func TestTransactionViewSeesDirtyState(t *testing.T) {
	chain, _, teardown := utxoCacheTestChain(t.Name())
	t.Cleanup(teardown)
	persisted := outpointFromInt(1)
	dirty := outpointFromInt(2)
	require.NoError(t, chain.utxoCache.addTxOut(persisted, &wire.TxOut{Value: 1000, PkScript: getValidP2PKHScript()}, false, 1))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, chain.utxoCache.addTxOut(dirty, &wire.TxOut{Value: 2000, PkScript: getValidP2PKHScript()}, false, 2))
	require.NoError(t, chain.utxoCache.addTxIn(wire.NewTxIn(&persisted, nil, nil), nil))
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&persisted, nil, nil))
	tx.AddTxIn(wire.NewTxIn(&dirty, nil, nil))
	view, err := chain.FetchUtxoView(btcutil.NewTx(tx))
	require.NoError(t, err)
	spent := view.LookupEntry(persisted)
	require.True(t, spent == nil || spent.IsSpent(), "a disk lookup must not resurrect a cached spent output")
	created := view.LookupEntry(dirty)
	require.NotNil(t, created)
	require.Equal(t, int64(2000), created.Amount())
	created.Spend()
	entry, cached := chain.utxoCache.cachedEntries.get(dirty)
	require.True(t, cached)
	require.False(t, entry.IsSpent(), "mutating a temporary view must not spend the dirty cache entry")
}

// TestPublicEntrySnapshot checks callers cannot mutate a shared cache entry through a public read.
func TestPublicEntrySnapshot(t *testing.T) {
	chain, _, teardown := utxoCacheTestChain(t.Name())
	t.Cleanup(teardown)
	op := outpointFromInt(1)
	require.NoError(t, chain.utxoCache.addTxOut(op, &wire.TxOut{Value: 1000, PkScript: getValidP2PKHScript()}, false, 1))
	snapshot, err := chain.FetchUtxoEntry(op)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	snapshot.Spend()
	cached, ok := chain.utxoCache.cachedEntries.get(op)
	require.True(t, ok)
	require.False(t, cached.IsSpent(), "a public read must return an independent snapshot")
}

// TestTransactionViewLeavesCache checks that the outputs that a view reads from
// the database don't stay in the shared cache.
func TestTransactionViewLeavesCache(t *testing.T) {
	chain, _, teardown := utxoCacheTestChain(t.Name())
	t.Cleanup(teardown)
	op := outpointFromInt(1)
	require.NoError(t, chain.utxoCache.addTxOut(op, &wire.TxOut{Value: 1000, PkScript: getValidP2PKHScript()}, false, 1))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	view, err := chain.FetchUtxoView(btcutil.NewTx(tx))
	require.NoError(t, err)
	require.NotNil(t, view.LookupEntry(op))
	require.Zero(t, chain.utxoCache.cachedEntries.length())
}
