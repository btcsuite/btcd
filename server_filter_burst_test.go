package main

import (
	"net"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/netsync"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

type addressedPipe struct{ net.Conn }

func (addressedPipe) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18444}
}

func (addressedPipe) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 18445}
}

// TestFilterReplyBurst verifies that one valid compact-filter request
// survives a temporarily delayed reader without losing its replies.
func TestFilterReplyBurst(t *testing.T) {
	params := chaincfg.RegressionNetParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "chain"), params.Net)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	idx := indexers.NewCfIndex(db, &params)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: &params, TimeSource: blockchain.NewMedianTime(),
		UtxoCacheMaxSize: 10 << 20,
		IndexManager:     indexers.NewManager(db, []indexers.Indexer{idx}),
	})
	require.NoError(t, err)
	const count = 64
	prev := *params.GenesisHash
	for i := int32(1); i <= count; i++ {
		script, err := txscript.NewScriptBuilder().AddInt64(int64(i)).AddInt64(0).Script()
		require.NoError(t, err)
		coinbase := wire.NewMsgTx(1)
		coinbase.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex}, SignatureScript: script, Sequence: wire.MaxTxInSequenceNum})
		coinbase.AddTxOut(&wire.TxOut{Value: blockchain.CalcBlockSubsidy(i, &params), PkScript: []byte{txscript.OP_TRUE}})
		block := &wire.MsgBlock{Header: wire.BlockHeader{
			Version: 4, PrevBlock: prev, MerkleRoot: coinbase.TxHash(),
			Timestamp: time.Now().Add(time.Duration(i-count) * time.Minute).Truncate(time.Second),
			Bits:      params.PowLimitBits,
		}, Transactions: []*wire.MsgTx{coinbase}}
		target := blockchain.CompactToBig(block.Header.Bits)
		for {
			hash := block.Header.BlockHash()
			if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
				break
			}
			block.Header.Nonce++
		}
		_, orphan, err := chain.ProcessBlock(btcutil.NewBlock(block), blockchain.BFNone)
		require.NoError(t, err)
		require.False(t, orphan)
		prev = block.BlockHash()
	}
	synctest.Test(t, func(t *testing.T) {
		sm, err := netsync.New(&netsync.Config{Chain: chain, ChainParams: &params, MaxPeers: 2})
		require.NoError(t, err)
		sm.Start()
		defer func() { _ = sm.Stop() }()
		require.True(t, sm.IsCurrent())
		s := &server{chain: chain, cfIndex: idx, syncManager: sm, services: wire.SFNodeNetwork | wire.SFNodeCF}
		sp := newServerPeer(s, false)
		ready := make(chan struct{})
		sp.Peer = peer.NewInboundPeer(&peer.Config{ChainParams: &params, Services: wire.SFNodeNetwork | wire.SFNodeCF, Listeners: peer.MessageListeners{OnVerAck: func(*peer.Peer, *wire.MsgVerAck) { close(ready) }}})
		local, remote := net.Pipe()
		defer func() { _ = remote.Close() }()
		defer sp.Disconnect()
		sp.AssociateConnection(addressedPipe{local})
		require.NoError(t, remote.SetDeadline(time.Now().Add(5*time.Second)))
		addr := wire.NewNetAddress(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18444}, wire.SFNodeNetwork)
		require.NoError(t, wire.WriteMessage(remote, wire.NewMsgVersion(addr, addr, 12345, count), wire.ProtocolVersion, params.Net))
		for {
			msg, _, err := wire.ReadMessage(remote, wire.ProtocolVersion, params.Net)
			require.NoError(t, err)
			if _, ok := msg.(*wire.MsgVerAck); ok {
				break
			}
		}
		require.NoError(t, wire.WriteMessage(remote, wire.NewMsgVerAck(), wire.ProtocolVersion, params.Net))
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("handshake did not complete")
		}

		request := wire.NewMsgGetCFilters(wire.GCSFilterRegular, 1, &prev)
		handlerDone := make(chan struct{})
		go func() {
			sp.OnGetCFilters(sp.Peer, request)
			close(handlerDone)
		}()
		synctest.Wait()
		if !sp.Connected() {
			t.Fatal("one legal 64-filter response burst disconnected a temporarily delayed reader")
		}
		for i := 0; i < count; i++ {
			msg, _, err := wire.ReadMessage(remote, wire.ProtocolVersion, params.Net)
			require.NoError(t, err)
			require.IsType(t, &wire.MsgCFilter{}, msg)
		}
		<-handlerDone
	})
}
