package blockchain

import (
	"bytes"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func mineReorgOrderBlock(t *testing.T, prev chainhash.Hash, height int32,
	ts int64, extra int64, txs []*wire.MsgTx, fee int64,
	params *chaincfg.Params) *btcutil.Block {

	t.Helper()

	anyone := []byte{txscript.OP_TRUE}
	cb := wire.NewMsgTx(2)
	cbScript, err := txscript.NewScriptBuilder().
		AddInt64(int64(height)).
		AddInt64(extra).
		Script()
	require.NoError(t, err)

	cb.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{},
			Index: math.MaxUint32,
		},
		SignatureScript: cbScript,
		Sequence:        wire.MaxTxInSequenceNum,
	})
	cb.AddTxOut(&wire.TxOut{
		Value:    CalcBlockSubsidy(height, params) + fee,
		PkScript: anyone,
	})

	msgBlock := &wire.MsgBlock{
		Header: wire.BlockHeader{
			Version:   0x20000000,
			PrevBlock: prev,
			Timestamp: time.Unix(ts, 0),
			Bits:      params.PowLimitBits,
		},
		Transactions: append([]*wire.MsgTx{cb}, txs...),
	}
	blk := btcutil.NewBlock(msgBlock)
	msgBlock.Header.MerkleRoot = CalcMerkleRoot(blk.Transactions(), false)

	target := CompactToBig(params.PowLimitBits)
	for nonce := uint32(0); ; nonce++ {
		msgBlock.Header.Nonce = nonce
		h := msgBlock.Header.BlockHash()
		if HashToBig(&h).Cmp(target) <= 0 {
			break
		}
	}

	var buf bytes.Buffer
	require.NoError(t, msgBlock.Serialize(&buf))
	parsed, err := btcutil.NewBlockFromBytes(buf.Bytes())
	require.NoError(t, err)
	return parsed
}

func makeReorgOrderSpend(prevHash chainhash.Hash, prevIdx uint32,
	outValues ...int64) *wire.MsgTx {

	anyone := []byte{txscript.OP_TRUE}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  prevHash,
			Index: prevIdx,
		},
		Sequence: wire.MaxTxInSequenceNum,
	})
	for _, val := range outValues {
		tx.AddTxOut(&wire.TxOut{
			Value:    val,
			PkScript: anyone,
		})
	}
	return tx
}

// TestReorgForwardSpendLeavesUtxoStateIntact checks that an out-of-order
// competing block cannot poison an honest chain or persist a phantom coinbase.
func TestReorgForwardSpendLeavesUtxoStateIntact(t *testing.T) {
	t.Run("scenario1_mainnet_bip30_skipped_honest_chain_ban", func(t *testing.T) {
		params := chaincfg.RegressionNetParams
		dbPath := filepath.Join(t.TempDir(), "blocks")
		db, err := database.Create(testDbType, dbPath, params.Net)
		require.NoError(t, err)
		defer db.Close()

		chain, err := New(&Config{
			DB:               db,
			ChainParams:      &params,
			TimeSource:       NewMedianTime(),
			SigCache:         txscript.NewSigCache(1000),
			HashCache:        txscript.NewHashCache(1000),
			UtxoCacheMaxSize: 50 * 1024 * 1024,
		})
		require.NoError(t, err)

		const coinbaseVal = 5_000_000_000
		baseTS := txscript.Bip16Activation.Unix() + 600
		prev := *params.GenesisHash
		var cbHashes [106]chainhash.Hash

		for h := int32(1); h <= 105; h++ {
			blk := mineReorgOrderBlock(
				t, prev, h, baseTS+int64(h)*10,
				int64(h), nil, 0, &params,
			)
			isMain, _, err := chain.ProcessBlock(blk, BFNone)
			require.NoError(t, err)
			require.True(t, isMain)
			prev = *blk.Hash()
			cbHashes[h] = *blk.Transactions()[0].Hash()

			// Mirror mainnet post-BIP34 where bip0030CheckNeeded is false.
			if h == 1 {
				params.BIP0034Height = 1
				h1 := *blk.Hash()
				params.BIP0034Hash = &h1
			}
		}

		txParent := makeReorgOrderSpend(
			cbHashes[1], 0, 2_500_000_000, 2_499_000_000,
		)
		txParentHash := txParent.TxHash()
		blockA1 := mineReorgOrderBlock(
			t, prev, 106, baseTS+1060, 106,
			[]*wire.MsgTx{txParent}, 1_000_000, &params,
		)
		isMain, _, err := chain.ProcessBlock(blockA1, BFNone)
		require.NoError(t, err)
		require.True(t, isMain)

		txBurn := makeReorgOrderSpend(cbHashes[2], 0, coinbaseVal-1_000_000)
		txChildEarly := makeReorgOrderSpend(txParentHash, 0, 2_498_000_000)
		txChildLate := makeReorgOrderSpend(txParentHash, 0, 2_497_000_000)
		blockB1 := mineReorgOrderBlock(
			t, prev, 106, baseTS+1061, 9001,
			[]*wire.MsgTx{txBurn, txChildEarly, txParent, txChildLate},
			1_000_000+1_000_000+2_000_000+3_000_000, &params,
		)
		isMain, _, err = chain.ProcessBlock(blockB1, BFNone)
		require.NoError(t, err)
		require.False(t, isMain)

		blockB2 := mineReorgOrderBlock(
			t, *blockB1.Hash(), 107, baseTS+1071, 9002,
			nil, 0, &params,
		)
		isMain, _, err = chain.ProcessBlock(blockB2, BFNone)
		require.False(t, isMain)
		require.Error(t, err)
		var ruleErr RuleError
		require.ErrorAs(t, err, &ruleErr,
			"expected RuleError(ErrMissingTxOut), got: %v (tip=%d)",
			err, chain.BestSnapshot().Height)
		require.Equal(t, ErrMissingTxOut, ruleErr.ErrorCode)

		// Honest block A2 spending cbHashes[2]:0 must connect.
		blockA2 := mineReorgOrderBlock(
			t, *blockA1.Hash(), 107, baseTS+1075, 107,
			[]*wire.MsgTx{txBurn}, 1_000_000, &params,
		)
		isMain, _, err = chain.ProcessBlock(blockA2, BFNone)
		require.NoError(t, err)
		require.True(t, isMain)
		require.Equal(t, int32(107), chain.BestSnapshot().Height)
	})

	t.Run("scenario2_phantom_coinbase_inflation_across_flush", func(t *testing.T) {
		params := chaincfg.RegressionNetParams
		dbPath := filepath.Join(t.TempDir(), "blocks")
		db, err := database.Create(testDbType, dbPath, params.Net)
		require.NoError(t, err)
		defer db.Close()

		chain, err := New(&Config{
			DB:               db,
			ChainParams:      &params,
			TimeSource:       NewMedianTime(),
			SigCache:         txscript.NewSigCache(1000),
			HashCache:        txscript.NewHashCache(1000),
			UtxoCacheMaxSize: 50 * 1024 * 1024,
		})
		require.NoError(t, err)

		baseTS := txscript.Bip16Activation.Unix() + 600
		prev := *params.GenesisHash
		var cbHashes [106]chainhash.Hash

		for h := int32(1); h <= 105; h++ {
			blk := mineReorgOrderBlock(
				t, prev, h, baseTS+int64(h)*10,
				int64(h), nil, 0, &params,
			)
			isMain, _, err := chain.ProcessBlock(blk, BFNone)
			require.NoError(t, err)
			require.True(t, isMain)
			prev = *blk.Hash()
			cbHashes[h] = *blk.Transactions()[0].Hash()

			if h == 1 {
				params.BIP0034Height = 1
				h1 := *blk.Hash()
				params.BIP0034Hash = &h1
			}
		}

		txParent := makeReorgOrderSpend(
			cbHashes[1], 0, 2_500_000_000, 2_499_000_000,
		)
		txParentHash := txParent.TxHash()
		blockA1 := mineReorgOrderBlock(
			t, prev, 106, baseTS+1060, 106,
			[]*wire.MsgTx{txParent}, 1_000_000, &params,
		)
		isMain, _, err := chain.ProcessBlock(blockA1, BFNone)
		require.NoError(t, err)
		require.True(t, isMain)

		txChildEarly := makeReorgOrderSpend(txParentHash, 0, 2_498_000_000)
		txChildLate := makeReorgOrderSpend(txParentHash, 0, 2_497_000_000)
		blockB1 := mineReorgOrderBlock(
			t, prev, 106, baseTS+1061, 9001,
			[]*wire.MsgTx{txChildEarly, txParent, txChildLate},
			1_000_000+2_000_000+3_000_000, &params,
		)
		cbB1Out := wire.OutPoint{
			Hash:  *blockB1.Transactions()[0].Hash(),
			Index: 0,
		}
		isMain, _, err = chain.ProcessBlock(blockB1, BFNone)
		require.NoError(t, err)
		require.False(t, isMain)

		blockB2 := mineReorgOrderBlock(
			t, *blockB1.Hash(), 107, baseTS+1071, 9002,
			nil, 0, &params,
		)
		isMain, _, err = chain.ProcessBlock(blockB2, BFNone)
		require.False(t, isMain)
		require.Error(t, err)
		var ruleErr RuleError
		require.ErrorAs(t, err, &ruleErr)
		require.Equal(t, ErrMissingTxOut, ruleErr.ErrorCode)

		// Connect honest A2 and flush cache to disk.
		blockA2 := mineReorgOrderBlock(
			t, *blockA1.Hash(), 107, baseTS+1075, 107,
			nil, 0, &params,
		)
		isMain, _, err = chain.ProcessBlock(blockA2, BFNone)
		require.NoError(t, err)
		require.True(t, isMain)
		require.NoError(t, chain.FlushUtxoCache(FlushRequired))

		// Phantom coinbase from rejected B1 must not be in UTXO set.
		phantom, err := chain.FetchUtxoEntry(cbB1Out)
		require.NoError(t, err)
		require.Nil(t, phantom,
			"phantom coinbase %v from rejected B1 leaked into UTXO set",
			cbB1Out)

		// Advance 98 more honest blocks to height 205 and try spending cbB1:0 at 206.
		tipHash := *blockA2.Hash()
		for h := int32(108); h <= 205; h++ {
			blk := mineReorgOrderBlock(
				t, tipHash, h, baseTS+int64(h)*10,
				int64(h), nil, 0, &params,
			)
			isMain, _, err := chain.ProcessBlock(blk, BFNone)
			require.NoError(t, err)
			require.True(t, isMain)
			tipHash = *blk.Hash()
		}

		txSpendPhantom := makeReorgOrderSpend(
			cbB1Out.Hash, 0, 5_006_000_000-1_000_000,
		)
		block206 := mineReorgOrderBlock(
			t, tipHash, 206, baseTS+2060, 206,
			[]*wire.MsgTx{txSpendPhantom}, 1_000_000, &params,
		)
		isMain, _, err = chain.ProcessBlock(block206, BFNone)
		require.False(t, isMain)
		require.Error(t, err)
	})
}
