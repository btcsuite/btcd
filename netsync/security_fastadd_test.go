package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestUnverifiedCheckpointCannotPoisonUtxoCache(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = []chaincfg.Checkpoint{{
		Height: 2,
		Hash:   &chainhash.Hash{3},
	}}

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	sm.ibdMode = true

	coinbase := createTestCoinbase(1, &params)
	coinbase.TxOut[0].Value++
	missingInput := wire.NewMsgTx(wire.TxVersion)
	missingInput.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{2},
			Index: 0,
		},
		Sequence: wire.MaxTxInSequenceNum,
	})
	missingInput.AddTxOut(&wire.TxOut{
		Value:    1,
		PkScript: []byte{txscript.OP_TRUE},
	})

	transactions := []*wire.MsgTx{coinbase, missingInput}
	utilTransactions := []*btcutil.Tx{
		btcutil.NewTx(coinbase), btcutil.NewTx(missingInput),
	}
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: blockchain.CalcMerkleRoot(utilTransactions, false),
		Timestamp:  params.GenesisBlock.Header.Timestamp.Add(time.Minute),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))
	forged := btcutil.NewBlock(&wire.MsgBlock{
		Header:       header,
		Transactions: transactions,
	})

	_, err := sm.chain.ProcessBlockHeader(
		&header, blockchain.BFNone, false,
	)
	require.NoError(t, err)
	_, flags := sm.checkHeadersList(forged.Hash())
	_, _, err = sm.chain.ProcessBlock(forged, flags)
	require.Error(t, err)

	honest := generateTestBlocks(t, &params, 1)[0]
	_, _, err = sm.chain.ProcessBlock(honest, blockchain.BFNone)
	require.NoError(t, err)
	require.Equal(t, int32(1), sm.chain.BestSnapshot().Height)

	require.NoError(t, sm.chain.FlushUtxoCache(blockchain.FlushRequired))
	outpoint := wire.OutPoint{Hash: coinbase.TxHash(), Index: 0}
	entry, err := sm.chain.FetchUtxoEntry(outpoint)
	require.NoError(t, err)
	require.Nil(t, entry, "a rejected block must not persist an output")
}

func testOverpayingBlock(t *testing.T, params *chaincfg.Params) *btcutil.Block {
	t.Helper()
	blockMsg := generateTestBlocks(t, params, 1)[0].MsgBlock()
	coinbase := blockMsg.Transactions[0]
	coinbase.TxOut[0].Value++
	blockMsg.Header.MerkleRoot = coinbase.TxHash()
	require.True(t, solveTestBlock(&blockMsg.Header, params))
	return btcutil.NewBlock(blockMsg)
}

func TestUnverifiedFastAddFlagDoesNotSkipValidation(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	block := testOverpayingBlock(t, &params)
	_, _, err := sm.chain.ProcessBlock(block, blockchain.BFFastAdd)
	require.Error(t, err)
	require.Equal(t, int32(0), sm.chain.BestSnapshot().Height)
}

func TestFastAddDoesNotPropagatePastCheckpointToOrphan(t *testing.T) {
	params := chaincfg.RegressionNetParams
	blocks := generateTestBlocks(t, &params, 3)
	params.Checkpoints = []chaincfg.Checkpoint{{
		Height: 2,
		Hash:   blocks[1].Hash(),
	}}

	childMsg := blocks[2].MsgBlock()
	childMsg.Transactions[0].TxOut[0].Value++
	childMsg.Header.MerkleRoot = childMsg.Transactions[0].TxHash()
	require.True(t, solveTestBlock(&childMsg.Header, &params))
	child := btcutil.NewBlock(childMsg)

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	sm.ibdMode = true
	for _, block := range []*btcutil.Block{blocks[0], blocks[1], child} {
		_, err := sm.chain.ProcessBlockHeader(
			&block.MsgBlock().Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}

	_, isOrphan, err := sm.chain.ProcessBlock(child, blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, isOrphan)

	_, flags := sm.checkHeadersList(blocks[0].Hash())
	require.Equal(t, blockchain.BFFastAdd, flags)
	_, _, err = sm.chain.ProcessBlock(blocks[0], flags)
	require.NoError(t, err)

	_, flags = sm.checkHeadersList(blocks[1].Hash())
	require.Equal(t, blockchain.BFFastAdd, flags)
	_, _, err = sm.chain.ProcessBlock(blocks[1], flags)
	require.Error(t, err)
	require.Equal(t, int32(2), sm.chain.BestSnapshot().Height)

	outpoint := wire.OutPoint{
		Hash: childMsg.Transactions[0].TxHash(), Index: 0,
	}
	entry, err := sm.chain.FetchUtxoEntry(outpoint)
	require.NoError(t, err)
	require.Nil(t, entry)
}
