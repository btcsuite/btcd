//go:build rpctest
// +build rpctest

package integration

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestInvalidateBlockMempool ensures that a deep rewind puts only the
// transactions of the newest ten blocks back into the mempool.
func TestInvalidateBlockMempool(t *testing.T) {
	r, err := rpctest.New(&chaincfg.RegressionNetParams, nil, nil, "")
	require.NoError(t, err)
	require.NoError(t, r.SetUp(true, 40))
	defer func() { require.NoError(t, r.TearDown()) }()

	addr, err := r.NewAddress()
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	// Mine blocks with one transaction each, more than are resurrected.
	const numBlocks, resurrected = 15, 10
	var (
		blocks []*chainhash.Hash
		txs    []*wire.MsgTx
	)
	for i := 0; i < numBlocks; i++ {
		txid, err := r.SendOutputs([]*wire.TxOut{{
			Value: btcutil.SatoshiPerBitcoin, PkScript: script,
		}}, 10)
		require.NoError(t, err)
		tx, err := r.Client.GetRawTransaction(txid)
		require.NoError(t, err)

		hashes, err := r.Client.Generate(1)
		require.NoError(t, err)
		block, err := r.Client.GetBlock(hashes[0])
		require.NoError(t, err)
		require.Len(t, block.Transactions, 2)

		blocks = append(blocks, hashes[0])
		txs = append(txs, tx.MsgTx())
	}

	require.NoError(t, r.Client.InvalidateBlock(blocks[0]))

	// The wallet picks its coins at random, so a newer transaction may
	// spend an output of one that is not put back.  It can't stay either.
	gone := make(map[chainhash.Hash]bool)
	var want []chainhash.Hash
	for i, tx := range txs {
		keep := i >= numBlocks-resurrected
		for _, in := range tx.TxIn {
			if gone[in.PreviousOutPoint.Hash] {
				keep = false
			}
		}
		if !keep {
			gone[tx.TxHash()] = true
			continue
		}
		want = append(want, tx.TxHash())
	}
	require.NotEmpty(t, want)

	pool, err := r.Client.GetRawMempool()
	require.NoError(t, err)
	got := make([]chainhash.Hash, len(pool))
	for i := range pool {
		got[i] = *pool[i]
	}
	require.ElementsMatch(t, want, got)
}
