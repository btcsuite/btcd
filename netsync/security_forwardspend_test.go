package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestForwardSpendDoesNotCorruptUtxoCache(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.CoinbaseMaturity = 1
	blocks := generateTestBlocks(t, &params, 2)

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	_, _, err := sm.chain.ProcessBlock(blocks[0], blockchain.BFNone)
	require.NoError(t, err)

	spend := func(input wire.OutPoint, values ...int64) *wire.MsgTx {
		tx := wire.NewMsgTx(wire.TxVersion)
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: input,
			Sequence:         wire.MaxTxInSequenceNum,
		})
		for _, value := range values {
			tx.AddTxOut(&wire.TxOut{
				Value:    value,
				PkScript: []byte{txscript.OP_TRUE},
			})
		}
		return tx
	}

	firstCoinbase := blocks[0].MsgBlock().Transactions[0]
	parent := spend(wire.OutPoint{
		Hash: firstCoinbase.TxHash(), Index: 0,
	}, 49e8)
	later := spend(wire.OutPoint{
		Hash: parent.TxHash(), Index: 0,
	}, 20e8, 28e8)
	forward := spend(wire.OutPoint{
		Hash: later.TxHash(), Index: 0,
	}, 19e8)
	last := spend(wire.OutPoint{
		Hash: later.TxHash(), Index: 1,
	}, 27e8)

	transactions := []*wire.MsgTx{
		createTestCoinbase(2, &params), parent, forward, later, last,
	}
	utilTransactions := make([]*btcutil.Tx, len(transactions))
	for i, tx := range transactions {
		utilTransactions[i] = btcutil.NewTx(tx)
	}
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *blocks[0].Hash(),
		MerkleRoot: blockchain.CalcMerkleRoot(utilTransactions, false),
		Timestamp:  txscript.Bip16Activation.Add(time.Minute),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))
	forged := btcutil.NewBlock(&wire.MsgBlock{
		Header:       header,
		Transactions: transactions,
	})

	_, _, err = sm.chain.ProcessBlock(forged, blockchain.BFNone)
	var ruleErr blockchain.RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, blockchain.ErrMissingTxOut, ruleErr.ErrorCode)
	require.Contains(t, ruleErr.Error(), later.TxHash().String()+":0")
	require.Equal(t, int32(1), sm.chain.BestSnapshot().Height)

	honest := blocks[1].MsgBlock()
	honestCoinbase := honest.Transactions[0]
	honestCoinbase.TxIn[0].SignatureScript = append(
		honestCoinbase.TxIn[0].SignatureScript, txscript.OP_0,
	)
	honest.Header.MerkleRoot = honestCoinbase.TxHash()
	require.True(t, solveTestBlock(&honest.Header, &params))
	_, _, err = sm.chain.ProcessBlock(
		btcutil.NewBlock(honest), blockchain.BFNone,
	)
	require.NoError(t, err)
	require.NoError(t, sm.chain.FlushUtxoCache(blockchain.FlushRequired))

	phantom := wire.OutPoint{Hash: parent.TxHash(), Index: 0}
	entry, err := sm.chain.FetchUtxoEntry(phantom)
	require.NoError(t, err)
	require.Nil(t, entry, "rejected block persisted an unspent output")
}
