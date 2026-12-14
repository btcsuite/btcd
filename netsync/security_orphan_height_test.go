package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestOrphanCoinbaseHeightNotTrusted keeps an orphan's unverified coinbase
// height out of peer bookkeeping and IBD selection.
func TestOrphanCoinbaseHeightNotTrusted(t *testing.T) {
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, tearDown := makeMockSyncManager(t, &params)
	t.Cleanup(tearDown)

	coinbase := createTestCoinbase(1, &params)
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  time.Now().Truncate(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header: header, Transactions: []*wire.MsgTx{coinbase},
	})
	_, orphan, err := sm.chain.ProcessBlock(block, blockchain.BFNone)
	require.NoError(t, err)
	require.False(t, orphan)
	require.Equal(t, int32(1), sm.chain.BestSnapshot().Height)
	require.True(t, sm.chain.IsCurrent())

	attacker := peer.NewInboundPeer(&peer.Config{
		ChainParams: sm.chainParams,
		Services:    wire.SFNodeNetwork,
	})
	attacker.UpdateLastBlockHeight(1)
	sm.peerStates[attacker] = &peerSyncState{
		syncCandidate:   true,
		requestedTxns:   make(map[chainhash.Hash]struct{}),
		requestedBlocks: make(map[chainhash.Hash]struct{}),
	}
	coinbase = createTestCoinbase(2_000_000_000, &params)
	missingParent := chainhash.Hash{1, 2, 3}
	header = wire.BlockHeader{
		Version:    4,
		PrevBlock:  missingParent,
		MerkleRoot: coinbase.TxHash(),
		Timestamp:  time.Now().Truncate(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))
	orphanBlock := btcutil.NewBlock(&wire.MsgBlock{
		Header: header, Transactions: []*wire.MsgTx{coinbase},
	})
	hash := orphanBlock.Hash()
	sm.requestedBlocks[*hash] = inFlightRequest{
		peer: attacker, requestedAt: time.Now(),
	}
	sm.peerStates[attacker].requestedBlocks[*hash] = struct{}{}
	sm.handleBlockMsg(&blockMsg{
		block: orphanBlock, peer: attacker, reply: make(chan struct{}, 1),
	})

	require.True(t, sm.chain.IsKnownOrphan(hash))
	require.Equal(t, int32(1), sm.chain.BestSnapshot().Height)
	require.Equal(t, int32(1), attacker.LastBlock())
	require.False(t, sm.isInIBDMode())
	sm.startSync()
	require.False(t, sm.ibdMode)
	require.Nil(t, sm.syncPeer)
}
