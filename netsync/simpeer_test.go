package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/simpeer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestDuplicateInvRequestsGetDataOnce verifies that receiving the same
// transaction inv twice from a peer results in only one getdata request for
// that hash.
func TestDuplicateInvRequestsGetDataOnce(t *testing.T) {
	params := chaincfg.SimNetParams
	params.Checkpoints = nil

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	// Mine one block with a recent timestamp so the chain is current and
	// inv processing is not skipped in IBD mode.
	cb := createTestCoinbase(1, &params)
	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: cb.TxHash(),
		Timestamp:  time.Now().Truncate(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, &params))

	block := btcutil.NewBlock(&wire.MsgBlock{
		Header:       header,
		Transactions: []*wire.MsgTx{cb},
	})
	_, _, err := sm.chain.ProcessBlock(block, blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, sm.chain.IsCurrent())

	invSeen := make(chan *wire.MsgInv, 2)
	sim, err := simpeer.New(&simpeer.Options{
		LocalConfig: &peer.Config{
			ChainParams: &params,
			Listeners: peer.MessageListeners{
				OnInv: func(p *peer.Peer, msg *wire.MsgInv) {
					sm.QueueInv(msg, p)
					invSeen <- msg
				},
			},
		},
	})
	require.NoError(t, err)
	defer func() { _ = sim.Close() }()

	sm.Start()
	defer func() { _ = sm.Stop() }()
	sm.NewPeer(sim.Local)

	sim.DuplicateNext()

	txHash := chainhash.Hash{0x42}
	inv := wire.NewMsgInv()
	inv.AddInvVect(wire.NewInvVect(wire.InvTypeTx, &txHash))
	require.NoError(t, sim.Send(inv))

	// Both copies of the inv must reach Local's listener.
	for i := 0; i < 2; i++ {
		select {
		case <-invSeen:
		case <-time.After(2 * time.Second):
			t.Fatalf("inv %d not delivered within 2s", i+1)
		}
	}

	// SyncPeerID is queued behind both invs in msgChan, so when it returns
	// the handler has processed both inv messages.
	_ = sm.SyncPeerID()

	// Queue a ping through Local's output queue and wait for it to be
	// written. Anything the manager queued before the barrier is written
	// before the ping and observable on Sent by the time done fires.
	done := make(chan struct{})
	sim.Local.QueueMessage(wire.NewMsgPing(1), done)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ping not written within 2s")
	}

	var gdHashes []chainhash.Hash
	for {
		select {
		case msg := <-sim.Sent:
			if gd, ok := msg.(*wire.MsgGetData); ok {
				for _, iv := range gd.InvList {
					gdHashes = append(gdHashes, iv.Hash)
				}
			}
			continue
		default:
		}

		break
	}

	require.Equal(t, []chainhash.Hash{txHash}, gdHashes)
}
