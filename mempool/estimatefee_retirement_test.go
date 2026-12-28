package mempool

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// feeRetirementTx creates a synthetic observation, without chain validation.
func feeRetirementTx(id uint32, height int32) *TxDesc {
	tx := wire.NewMsgTx(2)
	tx.LockTime = id
	return &TxDesc{TxDesc: mining.TxDesc{
		Tx:     btcutil.NewTx(tx),
		Height: height,
		Fee:    int64(id) * 1000,
	}}
}

// registerFeeRetirementBlock calls the production estimator with a synthetic
// block. Its unique header identifies rollback targets without claiming PoW.
func registerFeeRetirementBlock(t *testing.T, ef *FeeEstimator,
	txs ...*TxDesc) *btcutil.Block {

	t.Helper()
	height := ef.LastKnownHeight() + 1
	msg := wire.NewMsgBlock(&wire.BlockHeader{Nonce: uint32(height)})
	for _, tx := range txs {
		require.NoError(t, msg.AddTransaction(tx.Tx.MsgTx()))
	}
	block := btcutil.NewBlock(msg)
	block.SetHeight(height)
	require.NoError(t, ef.RegisterBlock(block))
	return block
}

func feeRetirementEstimates(t *testing.T,
	ef *FeeEstimator) [estimateFeeDepth]BtcPerKilobyte {

	t.Helper()
	var estimates [estimateFeeDepth]BtcPerKilobyte
	for i := range estimates {
		var err error
		estimates[i], err = ef.EstimateFee(uint32(i + 1))
		require.NoError(t, err)
	}
	return estimates
}

func assertFeeRetirementReferences(t *testing.T, ef *FeeEstimator) {
	t.Helper()
	assertCanonical := func(o *observedTransaction) {
		t.Helper()
		require.Contains(t, ef.observed, o.hash,
			"retained sample missing from serialization index")
		require.Same(t, o, ef.observed[o.hash],
			"retained sample must be the canonical observed object")
	}
	for _, bin := range ef.bin {
		for _, o := range bin {
			assertCanonical(o)
		}
	}
	for _, block := range ef.dropped {
		for _, o := range block.transactions {
			assertCanonical(o)
		}
	}
}

func feeRetirementHashes(observations []*observedTransaction) []chainhash.Hash {
	hashes := make([]chainhash.Hash, len(observations))
	for i, o := range observations {
		hashes[i] = o.hash
	}
	return hashes
}

// TestFeeEstimatorRetirement exercises actual estimator methods with synthetic
// observations and blocks. It does not validate a transaction or chain.
func TestFeeEstimatorRetirement(t *testing.T) {
	for _, rollback := range []uint32{0, 1, 2} {
		t.Run(fmt.Sprintf("rollback_%d", rollback), func(t *testing.T) {
			ef := newTestFeeEstimator(2, 1, rollback)
			var txs []*TxDesc
			var blocks []*btcutil.Block
			var checkpoints [][estimateFeeDepth]BtcPerKilobyte
			for id := uint32(1); id <= 5; id++ {
				tx := feeRetirementTx(id, ef.LastKnownHeight())
				ef.ObserveTransaction(tx)
				txs = append(txs, tx)
				blocks = append(blocks,
					registerFeeRetirementBlock(t, ef, tx))
				checkpoints = append(checkpoints,
					feeRetirementEstimates(t, ef))
				assertFeeRetirementReferences(t, ef)
				if rollback == 2 && id == 4 {
					require.Contains(t, ef.observed, *txs[0].Tx.Hash(),
						"sample must survive until its eviction record expires")
				}
			}

			// A's eviction record has expired. B is an old bin sample;
			// C and D remain needed only by retained rollback records.
			require.NotContains(t, ef.observed, *txs[0].Tx.Hash(),
				"unreferenced mined observation survived history rotation")
			require.Contains(t, ef.observed, *txs[1].Tx.Hash(),
				"old bin sample must survive independently of mined age")
			require.Equal(t, []chainhash.Hash{
				*txs[4].Tx.Hash(), *txs[1].Tx.Hash(),
			}, feeRetirementHashes(ef.bin[0]))
			require.Len(t, ef.observed, 2+int(rollback))
			require.Len(t, ef.dropped, int(rollback))
			for i, dropped := range ef.dropped {
				index := 5 - int(rollback) + i
				require.Equal(t, *blocks[index].Hash(), dropped.hash)
				require.Equal(t, []chainhash.Hash{*txs[index-1].Tx.Hash()},
					feeRetirementHashes(dropped.transactions))
			}
			for hash, o := range ef.observed {
				require.Equal(t, o.hash, hash)
				require.Equal(t, o.observed+1, o.mined)
			}
			if rollback == 2 {
				require.Contains(t, ef.observed, *txs[2].Tx.Hash(),
					"recent history must retain an older displaced sample")
			}

			// Serialization must preserve values, order and canonical aliases.
			saved := ef.Save()
			restored, err := RestoreFeeEstimator(saved)
			require.NoError(t, err)
			require.Equal(t, saved, restored.Save())
			require.Equal(t, ef.observed, restored.observed)
			for i, bin := range ef.bin {
				require.Len(t, restored.bin[i], len(bin))
				for j, o := range bin {
					require.Equal(t, o, restored.bin[i][j])
				}
			}
			require.Equal(t, ef.dropped, restored.dropped)
			assertFeeRetirementReferences(t, restored)
			require.Equal(t, checkpoints[4],
				feeRetirementEstimates(t, restored))

			for step := 0; step < int(rollback); step++ {
				index := 4 - step
				require.NoError(t, restored.Rollback(blocks[index].Hash()))
				require.Equal(t, checkpoints[index-1],
					feeRetirementEstimates(t, restored))
				require.Equal(t, []chainhash.Hash{
					*txs[index-1].Tx.Hash(), *txs[1].Tx.Hash(),
				}, feeRetirementHashes(restored.bin[0]))
				require.Equal(t, int32(mining.UnminedHeight),
					restored.observed[*txs[index].Tx.Hash()].mined)
				assertFeeRetirementReferences(t, restored)
			}
			require.Error(t, restored.Rollback(blocks[4-int(rollback)].Hash()))
		})
	}
}

func TestFeeEstimatorRetirementReinsertion(t *testing.T) {
	ef := newTestFeeEstimator(2, 1, 2)
	var lastTx *TxDesc
	var lastBlock *btcutil.Block
	for id := uint32(1); id <= 5; id++ {
		lastTx = feeRetirementTx(id, ef.LastKnownHeight())
		ef.ObserveTransaction(lastTx)
		lastBlock = registerFeeRetirementBlock(t, ef, lastTx)
	}
	saved := ef.Save()
	observation := ef.observed[*lastTx.Tx.Hash()]

	// Production reobserves disconnected transactions before estimator rollback.
	ef.ObserveTransaction(lastTx)
	require.Same(t, observation, ef.observed[*lastTx.Tx.Hash()])
	require.Equal(t, int32(5), observation.mined)
	require.NoError(t, ef.Rollback(lastBlock.Hash()))
	require.Equal(t, int32(mining.UnminedHeight), observation.mined)
	assertFeeRetirementReferences(t, ef)

	registerFeeRetirementBlock(t, ef, lastTx)
	require.Same(t, observation, ef.observed[*lastTx.Tx.Hash()])
	require.Equal(t, int32(5), observation.mined)
	assertFeeRetirementReferences(t, ef)
	require.Equal(t, saved, ef.Save())
}

func TestFeeEstimatorRetirementUnminedExpiry(t *testing.T) {
	for _, rollback := range []uint32{0, 1, 2} {
		t.Run(fmt.Sprintf("rollback_%d", rollback), func(t *testing.T) {
			ef := newTestFeeEstimator(2, 1, rollback)
			tx := feeRetirementTx(1, 0)
			ef.ObserveTransaction(tx)
			for height := 1; height < estimateFeeDepth; height++ {
				registerFeeRetirementBlock(t, ef)
			}
			require.Contains(t, ef.observed, *tx.Tx.Hash())
			require.Equal(t, int32(mining.UnminedHeight),
				ef.observed[*tx.Tx.Hash()].mined)
			registerFeeRetirementBlock(t, ef)
			require.NotContains(t, ef.observed, *tx.Tx.Hash())
		})
	}
}
