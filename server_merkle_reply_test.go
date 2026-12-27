package main

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/bloom"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestMerkleBlockReply checks that a filtered block with more matching
// transactions than a send queue holds reaches a peer that keeps reading.
func TestMerkleBlockReply(t *testing.T) {
	old := cfg
	cfg = &config{DisableBanning: true}
	defer func() { cfg = old }()
	params := chaincfg.RegressionNetParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "chain"), params.Net)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	chain, err := blockchain.New(&blockchain.Config{DB: db, ChainParams: &params,
		TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 10 << 20})
	require.NoError(t, err)
	prev := *params.GenesisHash
	var first *wire.MsgTx
	var last *wire.MsgBlock
	for i := int32(1); i <= 101; i++ {
		script, err := txscript.NewScriptBuilder().AddInt64(int64(i)).AddInt64(0).Script()
		require.NoError(t, err)
		cb := wire.NewMsgTx(1)
		cb.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex}, SignatureScript: script, Sequence: wire.MaxTxInSequenceNum})
		cb.AddTxOut(&wire.TxOut{Value: blockchain.CalcBlockSubsidy(i, &params), PkScript: []byte{txscript.OP_TRUE}})
		txs := []*wire.MsgTx{cb}
		if i == 1 {
			first = cb
		}
		if i == 101 {
			from := first
			for j := 0; j < 200; j++ {
				tx := wire.NewMsgTx(1)
				tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: from.TxHash()}, Sequence: wire.MaxTxInSequenceNum})
				tx.AddTxOut(&wire.TxOut{Value: from.TxOut[0].Value - 1000, PkScript: []byte{txscript.OP_TRUE}})
				txs = append(txs, tx)
				from = tx
			}
		}
		util := make([]*btcutil.Tx, len(txs))
		for k, tx := range txs {
			util[k] = btcutil.NewTx(tx)
		}
		block := &wire.MsgBlock{Header: wire.BlockHeader{Version: 4, PrevBlock: prev,
			MerkleRoot: blockchain.CalcMerkleRoot(util, false),
			Timestamp:  time.Now().Add(time.Duration(i-101) * time.Minute).Truncate(time.Second),
			Bits:       params.PowLimitBits}, Transactions: txs}
		for {
			h := block.Header.BlockHash()
			if blockchain.HashToBig(&h).Cmp(blockchain.CompactToBig(block.Header.Bits)) <= 0 {
				break
			}
			block.Header.Nonce++
		}
		_, orphan, err := chain.ProcessBlock(btcutil.NewBlock(block), blockchain.BFNone)
		require.NoError(t, err)
		require.False(t, orphan)
		prev, last = block.BlockHash(), block
	}
	s := &server{chain: chain, db: db, services: wire.SFNodeNetwork | wire.SFNodeBloom}
	sp := newServerPeer(s, false)
	ready := make(chan struct{})
	sp.Peer = peer.NewInboundPeer(&peer.Config{ChainParams: &params, Services: s.services,
		Listeners: peer.MessageListeners{OnVerAck: func(*peer.Peer, *wire.MsgVerAck) { close(ready) }}})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	remote, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	local, err := l.Accept()
	require.NoError(t, err)
	defer func() { _ = remote.Close() }()
	defer sp.Disconnect()
	sp.AssociateConnection(local)
	require.NoError(t, remote.SetDeadline(time.Now().Add(20*time.Second)))
	addr := wire.NewNetAddress(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18444}, wire.SFNodeNetwork)
	require.NoError(t, wire.WriteMessage(remote, wire.NewMsgVersion(addr, addr, 12345, 101), wire.ProtocolVersion, params.Net))
	for {
		msg, _, err := wire.ReadMessage(remote, wire.ProtocolVersion, params.Net)
		require.NoError(t, err)
		if _, ok := msg.(*wire.MsgVerAck); ok {
			break
		}
	}
	require.NoError(t, wire.WriteMessage(remote, wire.NewMsgVerAck(), wire.ProtocolVersion, params.Net))
	<-ready

	// A filter that matches every output of the block.
	f := bloom.NewFilter(10, 0, 0.0001, wire.BloomUpdateAll)
	f.Add([]byte{txscript.OP_TRUE})
	for _, tx := range last.Transactions {
		h := tx.TxHash()
		f.AddHash(&h)
	}
	sp.filter.Reload(f.MsgFilterLoad())

	got := make(chan int)
	go func() {
		n := 0
		for n < len(last.Transactions) {
			msg, _, err := wire.ReadMessage(remote, wire.ProtocolVersion, params.Net)
			if err != nil {
				break
			}
			if _, ok := msg.(*wire.MsgTx); ok {
				n++
			}
		}
		got <- n
	}()
	gd := wire.NewMsgGetData()
	hash := last.BlockHash()
	require.NoError(t, gd.AddInvVect(wire.NewInvVect(wire.InvTypeFilteredBlock, &hash)))
	sp.OnGetData(sp.Peer, gd)
	n := <-got
	require.True(t, sp.Connected())
	require.Equal(t, len(last.Transactions), n)
}
