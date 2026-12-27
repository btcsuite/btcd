// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/blockchain/deltasync"
	"github.com/btcsuite/btcd/blockchain/fullblocktests"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/netsync/dialer"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// testChain returns the valid blocks of btcd's consensus tests from height 1.
func testChain(t *testing.T) []*wire.MsgBlock {
	groups, err := fullblocktests.Generate(false)
	require.NoError(t, err)
	blocks := make(map[chainhash.Hash]*wire.MsgBlock)
	var tip *wire.MsgBlock
	for _, group := range groups {
		for _, instance := range group {
			switch e := instance.(type) {
			case fullblocktests.AcceptedBlock:
				blocks[e.Block.BlockHash()] = e.Block
				if e.IsMainChain {
					tip = e.Block
				}

			case fullblocktests.RejectedBlock:
				// The chain contains one block that is only
				// rejected because of its descendants.
				if e.Name == "b12" {
					blocks[e.Block.BlockHash()] = e.Block
				}
			}
		}
	}
	var chain []*wire.MsgBlock
	for tip != nil {
		chain = append([]*wire.MsgBlock{tip}, chain...)
		tip = blocks[tip.Header.PrevBlock]
	}

	return chain
}

// serve starts a node that has the chain and passes each block through answer,
// which may alter it, or return nil to say nothing.
func serve(t *testing.T, chain []*wire.MsgBlock, requests *atomic.Int64,
	answer func(*wire.MsgBlock) *wire.MsgBlock) string {

	blocks := make(map[chainhash.Hash]*wire.MsgBlock)
	for _, block := range chain {
		blocks[block.BlockHash()] = block
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	cfg := peer.Config{
		UserAgentName: "test", UserAgentVersion: "0",
		ChainParams: &chaincfg.RegressionNetParams,
		Services:    wire.SFNodeNetwork | wire.SFNodeWitness,
		NewestBlock: func() (*chainhash.Hash, int32, error) {
			hash := chain[len(chain)-1].BlockHash()
			return &hash, int32(len(chain)), nil
		},
		TrickleInterval: time.Second, AllowSelfConns: true,
		Listeners: peer.MessageListeners{
			OnGetHeaders: func(p *peer.Peer,
				msg *wire.MsgGetHeaders) {

				from := 0
				for i, block := range chain {
					if block.BlockHash() ==
						*msg.BlockLocatorHashes[0] {

						from = i + 1
					}
				}
				reply := wire.NewMsgHeaders()
				for _, block := range chain[from:] {
					_ = reply.AddBlockHeader(&block.Header)
				}
				p.QueueMessage(reply, nil)
			},
			OnGetData: func(p *peer.Peer, msg *wire.MsgGetData) {
				for _, inv := range msg.InvList {
					requests.Add(1)
					block := answer(blocks[inv.Hash])
					if block != nil {
						p.QueueMessageWithEncoding(
							block, nil,
							wire.WitnessEncoding,
						)
					}
				}
			},
		},
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			c := cfg
			peer.NewInboundPeer(&c).AssociateConnection(conn)
		}
	}()

	return listener.Addr().String()
}

// alter returns another block with the same hash, which is invalid.
func alter(b *wire.MsgBlock) *wire.MsgBlock {
	c := *b
	c.Transactions = append(slices.Clone(b.Transactions), b.Transactions[0])

	return &c
}

// TestSync downloads a chain from an honest, a lying and a silent node, resumes
// from the stored blocks, and validates them again without a network.
func TestSync(t *testing.T) {
	chain := testChain(t)
	var honest, lying, silent atomic.Int64
	opts := &Config{
		Params: &chaincfg.RegressionNetParams,
		Dir:    t.TempDir(), Peers: 3, Workers: 2, BufferMB: 32,
		Stop: int32(len(chain) - 20),
		Connect: []string{
			serve(t, chain, &silent, func(
				*wire.MsgBlock) *wire.MsgBlock {

				return nil
			}),
			serve(t, chain, &lying, alter),
			serve(t, chain, &honest, func(
				b *wire.MsgBlock) *wire.MsgBlock {

				return b
			}),
		},
	}
	require.NoError(t, run(t.Context(), opts))
	require.Positive(t, honest.Load())

	// Only the rest of the chain is requested now.
	opts.Connect = opts.Connect[2:]
	opts.Stop, opts.Bury = 0, 0
	honest.Store(0)
	require.NoError(t, run(t.Context(), opts))
	require.EqualValues(t, 20, honest.Load())

	opts.Offline = true
	require.NoError(t, run(t.Context(), opts))
	require.EqualValues(t, 20, honest.Load())

	// A missing block is an error without a network.
	path := filepath.Join(opts.Dir, "blocks", "00000.blocks")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(path, info.Size()-1))
	require.Error(t, run(t.Context(), opts))
}

// TestManyLiars checks that altered copies of one block can't end the sync of a
// valid chain, even if that block was not asked for.
func TestManyLiars(t *testing.T) {
	chain := testChain(t)
	bad := alter(chain[125])
	var requests atomic.Int64
	opts := &Config{
		Params: &chaincfg.RegressionNetParams,
		Dir:    t.TempDir(), Peers: 6, Workers: 2, BufferMB: 32,
	}
	for range 5 {
		opts.Connect = append(opts.Connect, serve(t, chain, &requests,
			func(*wire.MsgBlock) *wire.MsgBlock { return bad }))
	}
	opts.Connect = append(opts.Connect, serve(t, chain, &requests,
		func(b *wire.MsgBlock) *wire.MsgBlock {
			time.Sleep(time.Millisecond)
			return b
		}))
	require.NoError(t, run(t.Context(), opts))
}

// TestShare checks the buffers of machines with less memory, and that a sync gets
// through with tiny ones.
func TestShare(t *testing.T) {
	for memory, want := range map[uint64]int64{
		0: 800, 64 << 30: 800, 16 << 30: 800, 8 << 30: 400, 4 << 30: 200,
	} {
		require.Equal(t, want, (&Config{Memory: memory}).share(800))
	}
	for memory, want := range map[uint64]int{
		0: 768, 8 << 30: 384, 16 << 30: 768, 32 << 30: 1536,
		64 << 30: 2048, 256 << 30: 2048,
	} {
		c := &Config{Memory: memory, BufferMB: 768}
		require.Equal(t, want<<20, c.blockBuffer())
		c.BufferMB = 4096
		require.GreaterOrEqual(t, c.blockBuffer(), 4*want<<20/3)
	}

	chain := testChain(t)
	var requests atomic.Int64
	opts := &Config{
		Params: &chaincfg.RegressionNetParams, Memory: 1 << 20,
		Dir: t.TempDir(), Peers: 2, Workers: 2, BufferMB: 32,
		Connect: []string{serve(t, chain, &requests,
			func(b *wire.MsgBlock) *wire.MsgBlock { return b })},
	}
	require.NoError(t, run(t.Context(), opts))
}

// TestStoredBlockInvalid checks that an error in the last blocks is reported,
// although no more blocks are awaited then.
func TestStoredBlockInvalid(t *testing.T) {
	chain := testChain(t)
	var requests atomic.Int64
	opts := &Config{
		Params: &chaincfg.RegressionNetParams,
		Dir:    t.TempDir(), Peers: 1, Workers: 2, BufferMB: 32,
		Connect: []string{serve(t, chain, &requests,
			func(b *wire.MsgBlock) *wire.MsgBlock { return b })},
	}
	require.NoError(t, run(t.Context(), opts))
	archive, err := deltasync.OpenArchive(filepath.Join(opts.Dir, "blocks"))
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, alter(chain[4]).Serialize(&buf))
	require.NoError(t, archive.Put(5, buf.Bytes()))
	require.NoError(t, archive.Close())

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.Error(t, run(ctx, opts))
	require.NoError(t, ctx.Err())
}

// TestCancel checks that a sync without a useful peer can be ended.
func TestCancel(t *testing.T) {
	chain := testChain(t)
	var requests atomic.Int64
	opts := &Config{
		Params: &chaincfg.RegressionNetParams,
		Dir:    t.TempDir(), Peers: 1, Workers: 2, BufferMB: 32,
		Connect: []string{serve(t, chain, &requests, alter)},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, opts) }()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("still running")
	}

	// The node was tried again after it was dropped.
	require.Greater(t, requests.Load(), int64(1))
}

// TestBtcd hands a chain to the database of btcd, after an attempt that was cut
// short, and lets that go on with the blocks that follow. It does the same with a
// coin store, and compares the coins.
func TestBtcd(t *testing.T) {
	chain := testChain(t)
	dir := filepath.Join(t.TempDir(), "coins")
	db := testBtcd(t, chain, "")
	testBtcd(t, chain, dir)
	store, err := coinstore.Open(dir, coinstore.DefaultOptions())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.Flush())
	n, err := blockchain.VerifyCoins(db, store)
	require.NoError(t, err)
	require.Greater(t, n, 100)
}

func testBtcd(t *testing.T, chain []*wire.MsgBlock,
	coinDir string) database.DB {

	tip := len(chain) - 20
	var requests atomic.Int64
	db, err := database.Create(
		"ffldb", t.TempDir(), chaincfg.RegressionNetParams.Net,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	opts := &Config{
		Params: &chaincfg.RegressionNetParams,
		Dir:    t.TempDir(), DB: db, CheckpointEvery: time.Second,
		CoinDir: coinDir,
		Peers:   1, Workers: 2, BufferMB: 32, Stop: int32(tip),
		Connect: []string{serve(t, chain, &requests, func(
			b *wire.MsgBlock) *wire.MsgBlock {

			if b.BlockHash() == chain[tip-1].BlockHash() {
				return nil
			}
			return b
		})},
	}
	opts.tune = func(cfg *deltasync.Config) {
		cfg.Window, cfg.LeafWeight, cfg.SpillAt = 7, 10, 20
	}
	var first Progress
	opts.Progress = func(p Progress) {
		if first.Tip == 0 {
			first = p
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.Error(t, run(ctx, opts))
	require.Equal(t, Progress{
		Headers: int32(len(chain)), Tip: int32(tip),
	}, first)

	// All blocks but one are stored now, and what became of them was saved
	// when the sync was stopped.
	saved, joined := deltasync.SavedTip(filepath.Join(opts.Dir, "state"))
	require.EqualValues(t, tip, saved)
	require.False(t, joined)
	first = Progress{}
	requests.Store(0)
	opts.Connect = []string{serve(t, chain, &requests, func(
		b *wire.MsgBlock) *wire.MsgBlock {

		return b
	})}
	require.NoError(t, run(t.Context(), opts))
	require.EqualValues(t, 1, requests.Load())
	require.Positive(t, first.Blocks)
	require.Positive(t, first.Checked)
	require.NoDirExists(t, filepath.Join(opts.Dir, "state"))
	require.ErrorContains(t, run(t.Context(), opts), "already")

	node, err := openHeaders(opts)
	require.NoError(t, err)
	defer func() { require.NoError(t, node.Close()) }()
	require.EqualValues(t, tip, node.BestSnapshot().Height)
	require.Equal(t, chain[tip-1].BlockHash(), node.BestSnapshot().Hash)
	for _, block := range chain[tip:] {
		_, _, err := node.ProcessBlock(
			btcutil.NewBlock(block), blockchain.BFNone,
		)
		require.NoError(t, err)
	}
	require.EqualValues(t, len(chain), node.BestSnapshot().Height)
	require.NoError(t, node.FlushUtxoCache(blockchain.FlushRequired))

	return db
}

// TestChooseTip checks that the tip only stays when there are coins for it.
func TestChooseTip(t *testing.T) {
	for _, test := range []struct {
		stop, best, saved int32
		joined            bool
		want              int32
	}{
		{0, 1000, 0, false, 994},
		{0, 1000, 900, false, 994},
		{0, 1000, 900, true, 900},
		{0, 1000, 1001, true, 994},
		{950, 1000, 900, true, 950},
	} {
		got := chooseTip(&Config{Stop: test.stop, Bury: 6}, test.best,
			test.saved, test.joined)
		require.Equal(t, test.want, got, test)
	}
}

// TestPublicNode checks which addresses from others are used, and what their
// network is.
func TestPublicNode(t *testing.T) {
	for addr, want := range map[string]dialer.Node{
		"8.8.4.4":     {Addr: "8.8.4.4:7", Group: "8.8.0.0"},
		"2a01:4f8::1": {Addr: "[2a01:4f8::1]:7", Group: "2a01:4f8::"},
		"127.0.0.1":   {},
		"10.1.2.3":    {},
		"192.168.1.1": {},
		"169.254.1.1": {},
		"::1":         {},
		"fd00::1":     {},
		"nonsense":    {},
	} {
		node, ok := publicNode(net.ParseIP(addr), 7)
		require.Equal(t, want, node, addr)
		require.Equal(t, want.Addr != "", ok, addr)
	}
}

// TestOneConnectionPerNetwork checks that the pool applies the limit to the
// addresses that it gets from the DNS, and that it tries to use all of its slots.
func TestOneConnectionPerNetwork(t *testing.T) {
	var (
		mu     sync.Mutex
		dialed = make(map[string]int)
	)
	total := func() int {
		mu.Lock()
		defer mu.Unlock()

		return len(dialed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	params := chaincfg.RegressionNetParams
	params.DNSSeeds = []chaincfg.DNSSeed{{Host: "seed"}}
	opts := &Config{
		Params: &params, Peers: 8, AddPeers: []string{"8.8.1.1", "8.8.1.2"},
		Lookup: func(string) ([]net.IP, error) {
			var ips []net.IP
			for i := range byte(200) {
				ips = append(ips, net.IPv4(8, 8, 0, i))
			}
			for i := range byte(5) {
				ips = append(ips, net.IPv4(9, i, 0, 1))
			}
			return ips, nil
		},
		Dial: func(_, addr string, _ time.Duration) (net.Conn, error) {
			mu.Lock()
			dialed[addr]++
			mu.Unlock()
			<-ctx.Done()

			return nil, ctx.Err()
		},
	}
	newPeerPool(ctx, opts, nil)
	require.Eventually(t, func() bool { return total() == 8 },
		10*time.Second, 10*time.Millisecond)

	// A few more ticks change nothing.
	time.Sleep(time.Second)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, dialed, 8)
	groups := make(map[string]int)
	for addr := range dialed {
		groups[strings.Join(strings.Split(addr, ".")[:3], ".")]++
	}
	require.Equal(t, map[string]int{
		"8.8.1": 2, "8.8.0": 1, "9.0.0": 1, "9.1.0": 1, "9.2.0": 1,
		"9.3.0": 1, "9.4.0": 1,
	}, groups)
}

// TestUploadLimit syncs with a node that ends the connection when it is asked for a
// block, as one does that has reached its upload limit. It is tried less and less often.
func TestUploadLimit(t *testing.T) {
	chain := testChain(t)
	var (
		requests atomic.Int64
		mu       sync.Mutex
		last     net.Conn
		dialed   []time.Time
	)
	honest := serve(t, chain, &requests, func(b *wire.MsgBlock) *wire.MsgBlock {
		// This makes the sync take about four seconds.
		time.Sleep(4 * time.Second / time.Duration(len(chain)))
		return b
	})
	limited := serve(t, chain, &requests, func(*wire.MsgBlock) *wire.MsgBlock {
		mu.Lock()
		defer mu.Unlock()
		_ = last.Close()

		return nil
	})
	opts := &Config{
		Params: &chaincfg.RegressionNetParams,
		Dir:    t.TempDir(), Peers: 2, Workers: 2, BufferMB: 32,
		Connect: []string{honest, limited},
		Dial: func(network, addr string, timeout time.Duration) (
			net.Conn, error) {

			conn, err := net.DialTimeout(network, addr, timeout)
			if addr == limited && err == nil {
				mu.Lock()
				defer mu.Unlock()
				last = conn
				dialed = append(dialed, time.Now())
			}

			return conn, err
		},
	}
	require.NoError(t, Run(t.Context(), *opts))

	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(dialed), 3)
	require.Greater(t, dialed[2].Sub(dialed[1]), 1900*time.Millisecond)
}

// TestLargeBlocksWait syncs with a budget that the large blocks of the chain
// exceed together, over a connection that is read only when there is room.
func TestLargeBlocksWait(t *testing.T) {
	chain := testChain(t)
	var requests atomic.Int64
	honest := func(b *wire.MsgBlock) *wire.MsgBlock { return b }
	opts := &Config{
		Params: &chaincfg.RegressionNetParams, Dir: t.TempDir(),
		Peers: 2, Workers: 2, BufferMB: 1,
		Connect: []string{
			serve(t, chain, &requests, honest),
			serve(t, chain, &requests, honest),
		},
	}
	require.NoError(t, run(t.Context(), opts))
}

// TestFootprint compares the footprint of blocks with what they add to the heap.
func TestFootprint(t *testing.T) {
	for _, shape := range []struct {
		name                           string
		ins, outs, scriptSize, witness int
	}{
		{"typical", 2, 2, 22, 2},
		{"tiny outputs", 1, 3000, 1, 0},
		{"many inputs", 200, 1, 22, 2},
		{"large scripts", 1, 1, 9000, 0},
	} {
		var block wire.MsgBlock
		for block.SerializeSize() < 1_000_000 {
			tx := wire.NewMsgTx(2)
			for range shape.ins {
				in := wire.NewTxIn(&wire.OutPoint{}, nil, nil)
				for range shape.witness {
					in.Witness = append(in.Witness,
						make([]byte, 50))
				}
				tx.AddTxIn(in)
			}
			for range shape.outs {
				tx.AddTxOut(wire.NewTxOut(
					1, make([]byte, shape.scriptSize),
				))
			}
			for range 1 + 20_000/tx.SerializeSize() {
				require.NoError(t, block.AddTransaction(tx))
			}
		}
		var buf bytes.Buffer
		require.NoError(t, block.Serialize(&buf))

		heap := func() int {
			var stats runtime.MemStats
			runtime.GC()
			runtime.GC()
			runtime.ReadMemStats(&stats)
			return int(stats.HeapAlloc)
		}
		const copies = 8
		var kept [copies]*btcutil.Block
		size, before := 0, heap()
		for i := range kept {
			raw := bytes.Clone(buf.Bytes())
			msg := new(wire.MsgBlock)
			require.NoError(t, msg.Deserialize(bytes.NewReader(raw)))
			size += footprint(msg, raw)
			kept[i] = btcutil.NewBlockFromBlockAndBytes(msg, raw)
			for _, tx := range kept[i].Transactions() {
				tx.Hash()
				tx.WitnessHash()
			}
		}
		used := heap() - before
		runtime.KeepAlive(&kept)
		t.Logf("%s: %d bytes, heap %d, footprint %d", shape.name,
			copies*buf.Len(), used, size)
		require.InEpsilon(t, used, size, 0.25, shape.name)
	}
}
