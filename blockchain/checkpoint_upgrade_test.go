package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// TestStoredUnreachedCheckpointScripts checks startup against both valid
// blocks and a block connected through the older fast-add path.
func TestStoredUnreachedCheckpointScripts(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		name := "valid"
		if invalid {
			name = "invalid-old-chain"
		}
		t.Run(name, func(t *testing.T) {
			chain, params, tearDown := utxoCacheTestChain(
				"TestStoredUnreachedCheckpointScripts-" + name)
			t.Cleanup(tearDown)

			genesis := btcutil.NewBlock(params.GenesisBlock)
			genesis.SetHeight(0)
			first, _, err := newBlock(chain, genesis, nil)
			require.NoError(t, err)
			if invalid {
				first.MsgBlock().Transactions[0].TxOut[0].PkScript =
					[]byte{txscript.OP_FALSE}
				first.MsgBlock().Header.MerkleRoot =
					calcMerkleRoot(first.MsgBlock().Transactions)
				require.True(t, testhelper.SolveBlock(
					&first.MsgBlock().Header))
			}
			out := testhelper.MakeSpendableOutForTx(
				first.MsgBlock().Transactions[0], 0)
			_, orphan, err := chain.ProcessBlock(first, BFNone)
			require.NoError(t, err)
			require.False(t, orphan)

			checkpointHash := chainhash.Hash{0x42}
			checkpoints := []chaincfg.Checkpoint{{
				Height: 3, Hash: &checkpointHash,
			}}
			chain.checkpoints = checkpoints
			chain.checkpointsByHeight = map[int32]*chaincfg.Checkpoint{
				3: &checkpoints[0],
			}
			second, _, err := newBlock(chain, first,
				[]*testhelper.SpendableOut{&out})
			require.NoError(t, err)

			if invalid {
				// This bypasses the ProcessBlock guard to model the
				// persisted fast-add state from an older btcd binary.
				chain.chainLock.Lock()
				_, err = chain.maybeAcceptBlock(second, BFFastAdd)
				chain.chainLock.Unlock()
			} else {
				_, orphan, err = chain.ProcessBlock(second, BFNone)
				require.False(t, orphan)
			}
			require.NoError(t, err)
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))

			_, err = New(&Config{
				DB: chain.db, ChainParams: params,
				Checkpoints: checkpoints, TimeSource: NewMedianTime(),
			})
			if invalid {
				require.ErrorContains(t, err,
					"height 2 fails script validation")
				require.ErrorContains(t, err, "resync from genesis")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestUnstoredCheckpointHeaderRequiresReplay checks that a header-only
// checkpoint is not assumed to persist across a restart.
func TestUnstoredCheckpointHeaderRequiresReplay(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)

	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	first, _, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)
	first.MsgBlock().Transactions[0].TxOut[0].PkScript =
		[]byte{txscript.OP_FALSE}
	first.MsgBlock().Header.MerkleRoot =
		calcMerkleRoot(first.MsgBlock().Transactions)
	require.True(t, testhelper.SolveBlock(&first.MsgBlock().Header))
	out := testhelper.MakeSpendableOutForTx(
		first.MsgBlock().Transactions[0], 0)
	_, _, err = chain.ProcessBlock(first, BFNone)
	require.NoError(t, err)

	second, _, err := newBlock(chain, first,
		[]*testhelper.SpendableOut{&out})
	require.NoError(t, err)
	third, _, err := newBlock(chain, second, nil)
	require.NoError(t, err)
	checkpoints := []chaincfg.Checkpoint{{
		Height: 3, Hash: third.Hash(),
	}}
	chain.checkpoints = checkpoints
	chain.checkpointsByHeight = map[int32]*chaincfg.Checkpoint{
		3: &checkpoints[0],
	}
	_, err = chain.ProcessBlockHeader(&second.MsgBlock().Header, BFNone, false)
	require.NoError(t, err)
	_, err = chain.ProcessBlockHeader(&third.MsgBlock().Header, BFNone, false)
	require.NoError(t, err)

	chain.chainLock.Lock()
	_, err = chain.maybeAcceptBlock(second, BFFastAdd)
	chain.chainLock.Unlock()
	require.NoError(t, err)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	_, err = New(&Config{
		DB: chain.db, ChainParams: params,
		Checkpoints: checkpoints, TimeSource: NewMedianTime(),
	})
	require.ErrorContains(t, err, "height 2 fails script validation")
}

// TestStoredUnreachedCheckpointContext checks a contextual rule that the
// older fast-add path skipped even though its block scripts are valid.
func TestStoredUnreachedCheckpointContext(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)

	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	first, _, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)
	_, _, err = chain.ProcessBlock(first, BFNone)
	require.NoError(t, err)

	checkpointHash := chainhash.Hash{0x42}
	checkpoints := []chaincfg.Checkpoint{{Height: 3, Hash: &checkpointHash}}
	chain.checkpoints = checkpoints
	chain.checkpointsByHeight = map[int32]*chaincfg.Checkpoint{
		3: &checkpoints[0],
	}
	second, _, err := newBlock(chain, first, nil)
	require.NoError(t, err)
	second.MsgBlock().Header.Timestamp = first.MsgBlock().Header.Timestamp
	require.True(t, testhelper.SolveBlock(&second.MsgBlock().Header))

	chain.chainLock.Lock()
	_, err = chain.maybeAcceptBlock(second, BFFastAdd)
	chain.chainLock.Unlock()
	require.NoError(t, err)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))

	_, err = New(&Config{
		DB: chain.db, ChainParams: params,
		Checkpoints: checkpoints, TimeSource: NewMedianTime(),
	})
	require.ErrorContains(t, err, "height 2 fails context")
	require.ErrorContains(t, err, "resync from genesis")
}

// TestStoredUnreachedCheckpointInputs checks a connected block with valid
// scripts but an output value larger than its spent input.
func TestStoredUnreachedCheckpointInputs(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)

	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	first, _, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)
	out := testhelper.MakeSpendableOutForTx(
		first.MsgBlock().Transactions[0], 0)
	_, _, err = chain.ProcessBlock(first, BFNone)
	require.NoError(t, err)

	// Use a reached BIP34 anchor so this block needs no BIP30 lookup.
	params.BIP0034Height = 1
	params.BIP0034Hash = first.Hash()
	chain.chainParams.BIP0034Height = 1
	chain.chainParams.BIP0034Hash = first.Hash()
	checkpointHash := chainhash.Hash{0x42}
	checkpoints := []chaincfg.Checkpoint{{Height: 3, Hash: &checkpointHash}}
	chain.checkpoints = checkpoints
	chain.checkpointsByHeight = map[int32]*chaincfg.Checkpoint{
		3: &checkpoints[0],
	}
	second, _, err := newBlock(chain, first,
		[]*testhelper.SpendableOut{&out})
	require.NoError(t, err)
	second.MsgBlock().Transactions[1].TxOut[0].Value = int64(out.Amount) + 1
	second.MsgBlock().Header.MerkleRoot =
		calcMerkleRoot(second.MsgBlock().Transactions)
	require.True(t, testhelper.SolveBlock(&second.MsgBlock().Header))

	chain.chainLock.Lock()
	_, err = chain.maybeAcceptBlock(second, BFFastAdd)
	chain.chainLock.Unlock()
	require.NoError(t, err)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))

	_, err = New(&Config{
		DB: chain.db, ChainParams: params,
		Checkpoints: checkpoints, TimeSource: NewMedianTime(),
	})
	require.ErrorContains(t, err, "height 2 fails connection")
	require.ErrorContains(t, err, "resync from genesis")
}

// TestStoredUnreachedCheckpointPrunedHistory permits startup when an older
// active-chain block body has actually been pruned.
func TestStoredUnreachedCheckpointPrunedHistory(t *testing.T) {
	chain, params, tearDown := utxoCacheTestChain(t.Name())
	t.Cleanup(tearDown)

	genesis := btcutil.NewBlock(params.GenesisBlock)
	genesis.SetHeight(0)
	first, _, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)
	_, _, err = chain.ProcessBlock(first, BFNone)
	require.NoError(t, err)
	second, _, err := newBlock(chain, first, nil)
	require.NoError(t, err)
	_, _, err = chain.ProcessBlock(second, BFNone)
	require.NoError(t, err)
	third, _, err := newBlock(chain, second, nil)
	require.NoError(t, err)
	_, _, err = chain.ProcessBlock(third, BFNone)
	require.NoError(t, err)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))

	checkpointHash := chainhash.Hash{0x42}
	checkpoints := []chaincfg.Checkpoint{{
		Height: 4, Hash: &checkpointHash,
	}}
	db := chain.db
	for _, singleFile := range []bool{false, true} {
		verified, err := New(&Config{
			DB: &prunedSignetDB{
				DB: db, missing: *first.Hash(),
				genesis: *params.GenesisHash, singleFile: singleFile,
			},
			ChainParams: params, Checkpoints: checkpoints,
			TimeSource: NewMedianTime(),
		})
		require.NoError(t, err)
		require.Equal(t, *third.Hash(), verified.BestSnapshot().Hash)
	}
	_, err = New(&Config{
		DB: &prunedSignetDB{
			DB: db, missing: *second.Hash(), genesis: *params.GenesisHash,
		},
		ChainParams: params, Checkpoints: checkpoints,
		TimeSource: NewMedianTime(),
	})
	require.ErrorContains(t, err, "missing retained block")
	reachedCheckpoints := []chaincfg.Checkpoint{
		{Height: 1, Hash: first.Hash()}, checkpoints[0],
	}
	_, err = New(&Config{
		DB: &prunedSignetDB{
			DB: db, missing: *second.Hash(), genesis: *params.GenesisHash,
		},
		ChainParams: params, Checkpoints: reachedCheckpoints,
		TimeSource: NewMedianTime(),
	})
	require.ErrorContains(t, err, "missing retained block")

	// A gap is fine if the spend journal shows that the block was pruned.
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return dbPruneSpendJournalEntry(
			tx, []chainhash.Hash{*second.Hash()})
	}))
	_, err = New(&Config{
		DB: &prunedSignetDB{
			DB: db, missing: *second.Hash(), genesis: *params.GenesisHash,
		},
		ChainParams: params, Checkpoints: checkpoints,
		TimeSource: NewMedianTime(),
	})
	require.NoError(t, err)
}
