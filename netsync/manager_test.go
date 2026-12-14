package netsync

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// The package-level log variable is nil by default. Set it to the
// disabled logger so that log calls in the sync manager don't panic.
func init() {
	DisableLog()
}

// noopPeerNotifier is a no-op implementation of PeerNotifier for tests.
type noopPeerNotifier struct{}

func (noopPeerNotifier) AnnounceNewTransactions([]*mempool.TxDesc)            {}
func (noopPeerNotifier) UpdatePeerHeights(*chainhash.Hash, int32, *peer.Peer) {}
func (noopPeerNotifier) RelayInventory(*wire.InvVect, interface{})            {}
func (noopPeerNotifier) TransactionConfirmed(*btcutil.Tx)                     {}

// dbSetup is used to create a new db with the genesis block already inserted.
// It returns a teardown function the caller should invoke when done testing to
// clean up.  The database is stored under t.TempDir() which is automatically
// removed when the test finishes.
func dbSetup(t *testing.T, params *chaincfg.Params) (database.DB, func(), error) {
	dbPath := filepath.Join(t.TempDir(), "ffldb")
	db, err := database.Create("ffldb", dbPath, params.Net)
	if err != nil {
		return nil, nil, fmt.Errorf("error creating db: %v", err)
	}

	teardown := func() {
		db.Close()
	}

	return db, teardown, nil
}

// chainSetup is used to create a new db and chain instance with the genesis
// block already inserted.  In addition to the new chain instance, it returns
// a teardown function the caller should invoke when done testing to clean up.
func chainSetup(t *testing.T, params *chaincfg.Params) (
	*blockchain.BlockChain, func(), error) {

	db, teardown, err := dbSetup(t, params)
	if err != nil {
		return nil, nil, err
	}

	// Copy the chain params to ensure any modifications the tests do to
	// the chain parameters do not affect the global instance.
	paramsCopy := *params

	// Deep-copy deployment starters/enders so that parallel tests don't
	// race on the shared blockClock field written by SynchronizeClock.
	for i := range paramsCopy.Deployments {
		d := &paramsCopy.Deployments[i]
		if s, ok := d.DeploymentStarter.(*chaincfg.MedianTimeDeploymentStarter); ok {
			d.DeploymentStarter = chaincfg.NewMedianTimeDeploymentStarter(
				s.StartTime())
		}
		if e, ok := d.DeploymentEnder.(*chaincfg.MedianTimeDeploymentEnder); ok {
			d.DeploymentEnder = chaincfg.NewMedianTimeDeploymentEnder(
				e.EndTime())
		}
	}

	// Create the main chain instance.
	chain, err := blockchain.New(&blockchain.Config{
		DB:          db,
		Checkpoints: paramsCopy.Checkpoints,
		ChainParams: &paramsCopy,
		TimeSource:  blockchain.NewMedianTime(),
		SigCache:    txscript.NewSigCache(1000),
	})
	if err != nil {
		teardown()
		err := fmt.Errorf("failed to create chain instance: %v", err)
		return nil, nil, err
	}
	return chain, teardown, nil
}

// loadHeaders loads headers from mainnet from 1 to 11.
func loadHeaders(t *testing.T) []*wire.BlockHeader {
	testFile := "blockheaders-mainnet-1-11.txt"
	filename := filepath.Join("testdata/", testFile)

	file, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}

	headers := make([]*wire.BlockHeader, 0, 10)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		b, err := hex.DecodeString(line)
		if err != nil {
			t.Fatalf("failed to read block headers from file %v", testFile)
		}

		r := bytes.NewReader(b)
		header := new(wire.BlockHeader)
		header.Deserialize(r)

		headers = append(headers, header)
	}

	return headers
}

func makeMockSyncManager(t *testing.T,
	params *chaincfg.Params) (*SyncManager, func()) {

	t.Helper()

	chain, tearDown, err := chainSetup(t, params)
	require.NoError(t, err)

	sm, err := New(&Config{
		PeerNotifier: noopPeerNotifier{},
		Chain:        chain,
		TxMemPool:    mempool.New(&mempool.Config{ChainParams: params}),
		ChainParams:  params,
	})
	require.NoError(t, err)

	return sm, tearDown
}

func TestCheckHeadersList(t *testing.T) {
	// Set params to mainnet with a checkpoint at block 11.
	params := chaincfg.MainNetParams
	checkpointHeight := int32(11)
	checkpointHash, err := chainhash.NewHashFromStr(
		"0000000097be56d606cdd9c54b04d4747e957d3608abe69198c661f2add73073")
	if err != nil {
		t.Fatal(err)
	}
	params.Checkpoints = []chaincfg.Checkpoint{
		{
			Height: checkpointHeight,
			Hash:   checkpointHash,
		},
	}

	// Create mock SyncManager.
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	// Setup SyncManager with headers processed.
	headers := loadHeaders(t)
	for _, header := range headers {
		isMainChain, err := sm.chain.ProcessBlockHeader(
			header, blockchain.BFNone, false)
		if err != nil {
			t.Fatal(err)
		}

		if !isMainChain {
			t.Fatalf("expected block header %v to be in the main chain",
				header.BlockHash())
		}
	}

	tests := []struct {
		hash              string
		isCheckpointBlock bool
		behaviorFlags     blockchain.BehaviorFlags
	}{
		{
			hash:              chaincfg.MainNetParams.GenesisHash.String(),
			isCheckpointBlock: false,
			behaviorFlags:     blockchain.BFFastAdd,
		},
		{
			// Block 10.
			hash:              "000000002c05cc2e78923c34df87fd108b22221ac6076c18f3ade378a4d915e9",
			isCheckpointBlock: false,
			behaviorFlags:     blockchain.BFFastAdd,
		},
		{
			// Block 11.
			hash:              "0000000097be56d606cdd9c54b04d4747e957d3608abe69198c661f2add73073",
			isCheckpointBlock: true,
			behaviorFlags:     blockchain.BFFastAdd,
		},
		{
			// Block 12.
			hash:              "0000000027c2488e2510d1acf4369787784fa20ee084c258b58d9fbd43802b5e",
			isCheckpointBlock: false,
			behaviorFlags:     blockchain.BFNone,
		},
	}

	for _, test := range tests {
		hash, err := chainhash.NewHashFromStr(test.hash)
		if err != nil {
			t.Errorf("NewHashFromStr: %v", err)
			continue
		}

		// Make sure that when the ibd mode is off, we always get
		// false and BFNone.
		sm.ibdMode = false
		isCheckpoint, gotFlags := sm.checkHeadersList(hash)
		require.Equal(t, false, isCheckpoint)
		require.Equal(t, blockchain.BFNone, gotFlags)

		// Now check that the test values are correct.
		sm.ibdMode = true
		isCheckpoint, gotFlags = sm.checkHeadersList(hash)
		require.Equal(t, test.isCheckpointBlock, isCheckpoint)
		require.Equal(t, test.behaviorFlags, gotFlags)
	}
}

func TestFetchHigherPeers(t *testing.T) {
	// Create mock SyncManager.
	sm, tearDown := makeMockSyncManager(t, &chaincfg.MainNetParams)
	defer tearDown()

	tests := []struct {
		peerHeights       []int32
		peerSyncCandidate []bool
		height            int32
		expectedCnt       int
	}{
		{
			peerHeights:       []int32{9, 10, 10, 10},
			peerSyncCandidate: []bool{true, true, true, true},
			height:            5,
			expectedCnt:       4,
		},

		{
			peerHeights:       []int32{9, 10, 10, 10},
			peerSyncCandidate: []bool{false, false, true, true},
			height:            5,
			expectedCnt:       2,
		},

		{
			peerHeights:       []int32{1, 100, 100, 100, 100},
			peerSyncCandidate: []bool{true, false, true, true, false},
			height:            100,
			expectedCnt:       0,
		},
	}

	for _, test := range tests {
		// Setup peers.
		sm.peerStates = make(map[*peer.Peer]*peerSyncState)
		for i, height := range test.peerHeights {
			peer := peer.NewInboundPeer(&peer.Config{})
			peer.UpdateLastBlockHeight(height)
			sm.peerStates[peer] = &peerSyncState{
				syncCandidate:   test.peerSyncCandidate[i],
				requestedTxns:   make(map[chainhash.Hash]struct{}),
				requestedBlocks: make(map[chainhash.Hash]struct{}),
			}
		}

		// Fetch higher peers and assert.
		peers := sm.fetchHigherPeers(test.height)
		require.Equal(t, test.expectedCnt, len(peers))

		for _, peer := range peers {
			state, found := sm.peerStates[peer]
			require.True(t, found)
			require.True(t, state.syncCandidate)
		}
	}
}

// mockTimeSource is used to trick the BlockChain instance to think that we're
// in the past.  This is so that we can force it to return true for isCurrent().
type mockTimeSource struct {
	adjustedTime time.Time
}

// AdjustedTime returns the internal adjustedTime.
//
// Part of the MedianTimeSource interface implementation.
func (m *mockTimeSource) AdjustedTime() time.Time {
	return m.adjustedTime
}

// AddTimeSample isn't relevant so we just leave it as emtpy.
//
// Part of the MedianTimeSource interface implementation.
func (m *mockTimeSource) AddTimeSample(id string, timeVal time.Time) {
	// purposely left empty
}

// Offset isn't relevant so we just return 0.
//
// Part of the MedianTimeSource interface implementation.
func (m *mockTimeSource) Offset() time.Duration {
	return 0
}

// TestBuildBlockRequestSkipsInflightBlocks verifies that buildBlockRequest
// does not re-request blocks that are already in sm.requestedBlocks.  When
// the pipeline refill threshold triggers fetchHeaderBlocks while blocks are
// still in-flight, re-requesting them causes the peer to send duplicates.
// The first copy gets processed (removing the hash from requestedBlocks),
// and the second copy then arrives as "unrequested", disconnecting the peer.
func TestBuildBlockRequestSkipsInflightBlocks(t *testing.T) {
	tests := []struct {
		name string
		// inflightHeights are the block heights already in
		// requestedBlocks before calling buildBlockRequest.
		inflightHeights []int32
		// wantRequestedHeights are the block heights that should
		// appear in the returned getdata message.
		wantRequestedHeights []int32
	}{
		{
			name:                 "no blocks in-flight requests all",
			inflightHeights:      nil,
			wantRequestedHeights: []int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
		},
		{
			name:                 "all blocks in-flight requests none",
			inflightHeights:      []int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
			wantRequestedHeights: nil,
		},
		{
			name:                 "first 5 in-flight requests remaining 6",
			inflightHeights:      []int32{1, 2, 3, 4, 5},
			wantRequestedHeights: []int32{6, 7, 8, 9, 10, 11},
		},
		{
			name:                 "last 6 in-flight requests first 5",
			inflightHeights:      []int32{6, 7, 8, 9, 10, 11},
			wantRequestedHeights: []int32{1, 2, 3, 4, 5},
		},
		{
			name:                 "scattered in-flight requests gaps",
			inflightHeights:      []int32{2, 4, 6, 8, 10},
			wantRequestedHeights: []int32{1, 3, 5, 7, 9, 11},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := chaincfg.MainNetParams
			params.Checkpoints = nil
			sm, tearDown := makeMockSyncManager(t, &params)
			defer tearDown()

			// Process headers 1-11 so the header chain is
			// ahead of the block chain.
			headers := loadHeaders(t)
			for _, header := range headers {
				_, err := sm.chain.ProcessBlockHeader(
					header, blockchain.BFNone, false)
				require.NoError(t, err)
			}

			// Set up a disconnected peer as syncPeer.
			syncPeer := peer.NewInboundPeer(&peer.Config{})
			sm.syncPeer = syncPeer
			syncPeerState := &peerSyncState{
				requestedTxns:   make(map[chainhash.Hash]struct{}),
				requestedBlocks: make(map[chainhash.Hash]struct{}),
			}
			sm.peerStates[syncPeer] = syncPeerState

			// Pre-populate in-flight blocks.
			for _, h := range tc.inflightHeights {
				hash, err := sm.chain.HeaderHashByHeight(h)
				require.NoError(t, err)
				sm.requestedBlocks[*hash] = struct{}{}
				syncPeerState.requestedBlocks[*hash] = struct{}{}
			}

			gdmsg := sm.buildBlockRequest(syncPeer)

			// Collect the hashes from the getdata message.
			got := make(map[chainhash.Hash]struct{}, len(gdmsg.InvList))
			for _, iv := range gdmsg.InvList {
				got[iv.Hash] = struct{}{}
			}

			require.Equal(t, len(tc.wantRequestedHeights), len(gdmsg.InvList))
			for _, h := range tc.wantRequestedHeights {
				hash, err := sm.chain.HeaderHashByHeight(h)
				require.NoError(t, err)
				require.Contains(t, got, *hash,
					"block at height %d should be requested", h)
			}
			for _, h := range tc.inflightHeights {
				hash, err := sm.chain.HeaderHashByHeight(h)
				require.NoError(t, err)
				require.NotContains(t, got, *hash,
					"in-flight block at height %d should not be re-requested", h)
			}
		})
	}
}

func TestIsInIBDMode(t *testing.T) {
	tests := []struct {
		peerState  map[*peer.Peer]*peerSyncState
		params     *chaincfg.Params
		timesource *mockTimeSource
		isIBDMode  bool
	}{
		// Is not current, higher peers.
		{
			params: &chaincfg.MainNetParams,
			peerState: func() map[*peer.Peer]*peerSyncState {
				ps := make(map[*peer.Peer]*peerSyncState)
				peer := peer.NewInboundPeer(&peer.Config{})
				peer.UpdateLastBlockHeight(900_000)
				ps[peer] = &peerSyncState{
					syncCandidate:   true,
					requestedTxns:   make(map[chainhash.Hash]struct{}),
					requestedBlocks: make(map[chainhash.Hash]struct{}),
				}
				return ps
			}(),
			timesource: nil,
			isIBDMode:  true,
		},
		// Is not current, no higher peers.
		{
			params: &chaincfg.MainNetParams,
			peerState: func() map[*peer.Peer]*peerSyncState {
				ps := make(map[*peer.Peer]*peerSyncState)
				peer := peer.NewInboundPeer(&peer.Config{})
				peer.UpdateLastBlockHeight(0)
				ps[peer] = &peerSyncState{
					syncCandidate:   true,
					requestedTxns:   make(map[chainhash.Hash]struct{}),
					requestedBlocks: make(map[chainhash.Hash]struct{}),
				}
				return ps
			}(),
			timesource: nil,
			isIBDMode:  true,
		},
		// Is current, higher peers.
		{
			params: func() *chaincfg.Params {
				params := chaincfg.MainNetParams
				params.Checkpoints = nil
				return &params
			}(),
			peerState: func() map[*peer.Peer]*peerSyncState {
				ps := make(map[*peer.Peer]*peerSyncState)
				peer := peer.NewInboundPeer(&peer.Config{})
				peer.UpdateLastBlockHeight(900_000)
				ps[peer] = &peerSyncState{
					syncCandidate:   true,
					requestedTxns:   make(map[chainhash.Hash]struct{}),
					requestedBlocks: make(map[chainhash.Hash]struct{}),
				}
				return ps
			}(),
			timesource: &mockTimeSource{
				chaincfg.MainNetParams.GenesisBlock.Header.Timestamp,
			},
			isIBDMode: true,
		},
		// Is current, no higher peers.
		{
			params: func() *chaincfg.Params {
				params := chaincfg.MainNetParams
				params.Checkpoints = nil
				return &params
			}(),
			peerState: func() map[*peer.Peer]*peerSyncState {
				ps := make(map[*peer.Peer]*peerSyncState)
				peer := peer.NewInboundPeer(&peer.Config{})
				peer.UpdateLastBlockHeight(0)
				ps[peer] = &peerSyncState{
					syncCandidate:   true,
					requestedTxns:   make(map[chainhash.Hash]struct{}),
					requestedBlocks: make(map[chainhash.Hash]struct{}),
				}
				return ps
			}(),
			timesource: &mockTimeSource{
				chaincfg.MainNetParams.GenesisBlock.Header.Timestamp,
			},
			isIBDMode: false,
		},
	}

	for _, test := range tests {
		db, tearDown, err := dbSetup(t, test.params)
		if err != nil {
			tearDown()
			t.Fatal(err)
		}

		timesource := blockchain.NewMedianTime()
		if test.timesource != nil {
			timesource = test.timesource
		}

		// Create the main chain instance.
		chain, err := blockchain.New(&blockchain.Config{
			DB:          db,
			Checkpoints: test.params.Checkpoints,
			ChainParams: test.params,
			TimeSource:  timesource,
			SigCache:    txscript.NewSigCache(1000),
		})
		if err != nil {
			tearDown()
			t.Fatal(err)
		}
		emptyPool := mempool.New(&mempool.Config{
			ChainParams: test.params,
		})
		sm, err := New(&Config{
			Chain:       chain,
			TxMemPool:   emptyPool,
			ChainParams: test.params,
		})
		if err != nil {
			tearDown()
			t.Fatal(err)
		}

		// Run test and assert.
		sm.peerStates = test.peerState
		got := sm.isInIBDMode()
		require.Equal(t, test.isIBDMode, got)
		tearDown()
	}
}

// createTestCoinbase creates a minimal coinbase transaction for the given
// block height.  The signature script encodes the height to ensure unique
// transaction hashes across blocks.
func createTestCoinbase(height int32, params *chaincfg.Params) *wire.MsgTx {
	tx := wire.NewMsgTx(wire.TxVersion)

	// Encode the height as a minimally encoded script integer and add a trailing
	// OP_0 so the script also satisfies the generic coinbase-length checks.
	sigScript, err := txscript.NewScriptBuilder().
		AddInt64(int64(height)).
		AddInt64(0).
		Script()
	if err != nil {
		panic(fmt.Sprintf("unable to encode coinbase height %d: %v",
			height, err))
	}

	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{},
			Index: wire.MaxPrevOutIndex,
		},
		SignatureScript: sigScript,
		Sequence:        wire.MaxTxInSequenceNum,
	})

	tx.AddTxOut(&wire.TxOut{
		Value:    blockchain.CalcBlockSubsidy(height, params),
		PkScript: []byte{txscript.OP_TRUE},
	})

	return tx
}

// solveTestBlock finds a nonce that satisfies the proof of work for the given
// header.  With regression test parameters the difficulty is minimal and a
// solution is found almost immediately.
func solveTestBlock(header *wire.BlockHeader, params *chaincfg.Params) bool {
	target := blockchain.CompactToBig(params.PowLimitBits)
	for nonce := uint32(0); nonce < math.MaxUint32; nonce++ {
		header.Nonce = nonce
		hash := header.BlockHash()
		if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
			return true
		}
	}

	return false
}

// generateTestBlocks creates count valid blocks chaining from the genesis
// block of the given params. Each block contains only a coinbase transaction.
//
// The timestamps start from the current time so the chain is IsCurrent at
// any height, which keeps the near-tip sync paths reachable (a chain built
// from the 2011 regtest genesis timestamp is never current).
func generateTestBlocks(
	t *testing.T, params *chaincfg.Params, count int) []*btcutil.Block {

	t.Helper()

	blocks := make([]*btcutil.Block, 0, count)
	prevHash := params.GenesisHash
	prevTime := time.Now().Truncate(time.Minute)

	for h := int32(1); h <= int32(count); h++ {
		cb := createTestCoinbase(h, params)
		merkleRoot := cb.TxHash()

		header := wire.BlockHeader{
			// Regtest enforces the BIP34/65/66 version floor from height 1.
			Version:    4,
			PrevBlock:  *prevHash,
			MerkleRoot: merkleRoot,
			Timestamp:  prevTime.Add(time.Minute),
			Bits:       params.PowLimitBits,
		}
		require.True(t, solveTestBlock(&header, params),
			"failed to solve block at height %d", h)

		msgBlock := &wire.MsgBlock{
			Header:       header,
			Transactions: []*wire.MsgTx{cb},
		}
		block := btcutil.NewBlock(msgBlock)
		blocks = append(blocks, block)

		bh := block.Hash()
		prevHash = bh
		prevTime = header.Timestamp
	}

	return blocks
}

// TestSyncStateMachine exercises the end-to-end IBD sync flow:
//
//	┌→ startSync
//	│      ↓
//	│  fetchHeaders
//	│      ↓
//	│  handleHeadersMsg
//	│      ↓
//	│  fetchHeaderBlocks ←┐
//	│      ↓              │ (refill)
//	│  handleBlockMsg ────┘──→ IBD complete
//	│
//	│  (stall detected at any phase above)
//	│      ↓
//	│  handleStallSample
//	│      ↓
//	└── handleDonePeerMsg
//
// It verifies that header processing transitions to block download, that the
// pipeline refill path in handleBlockMsg is exercised, and that IBD mode is
// properly cleared once the chain catches up to the best header.
//
// The "fresh ibd" case tests a complete sync from genesis: headers are fetched
// and then blocks are downloaded.
//
// The "stall before any headers" and "stall mid header download" cases test
// recovery when the sync peer stalls during header download.  A replacement
// peer delivers the remaining (or all) headers and then all blocks.
//
// The "headers complete peer stalls on blocks" case tests recovery when the
// sync peer delivers all headers but stalls before sending any blocks; a
// replacement peer downloads all blocks.
//
// The "stalled sync peer recovery" case tests recovery mid-block-download: a
// sync peer stops responding after some blocks, handleStallSample detects the
// inactivity, the stalled peer is disconnected, and a replacement peer
// finishes IBD.
//
// The "stall mid headers then stall on blocks" case combines both failure
// modes: one peer stalls during headers (peer 2 takes over and finishes
// headers), then peer 2 stalls during block download (peer 3 finishes blocks).
// This exercises recovery across three distinct peers.
func TestSyncStateMachine(t *testing.T) {
	t.Parallel()

	const testTotalBlocks = 2 * minInFlightBlocks

	tests := []struct {
		name        string
		totalBlocks int

		// stallHeadersAfter, when >= 0, triggers a stall during
		// header download: deliver this many headers, then stall
		// the sync peer and verify a replacement finishes header
		// download.  Set to -1 for no header stall.
		stallHeadersAfter int

		// stallAfter, when >= 0, triggers a stall during block
		// download: deliver all headers, then process this many
		// blocks before stalling.  Set to -1 for no block stall.
		stallAfter int
	}{
		{
			name:              "fresh ibd",
			totalBlocks:       testTotalBlocks,
			stallHeadersAfter: -1,
			stallAfter:        -1,
		},
		{
			name:              "stall before any headers",
			totalBlocks:       testTotalBlocks,
			stallHeadersAfter: 0,
			stallAfter:        -1,
		},
		{
			name:              "stall mid header download",
			totalBlocks:       testTotalBlocks,
			stallHeadersAfter: testTotalBlocks / 2,
			stallAfter:        -1,
		},
		{
			name:              "headers complete peer stalls on blocks",
			totalBlocks:       testTotalBlocks,
			stallHeadersAfter: -1,
			stallAfter:        0,
		},
		{
			name:              "stalled sync peer recovery",
			totalBlocks:       testTotalBlocks,
			stallHeadersAfter: -1,
			stallAfter:        5,
		},
		{
			name:              "stall mid headers then stall on blocks",
			totalBlocks:       testTotalBlocks,
			stallHeadersAfter: testTotalBlocks / 2,
			stallAfter:        5,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			params := chaincfg.RegressionNetParams
			params.Checkpoints = nil

			sm, tearDown := makeMockSyncManager(t, &params)
			defer tearDown()

			blocks := generateTestBlocks(t, &params, tc.totalBlocks)

			// Register a sync candidate and call startSync,
			// which activates IBD mode and sends getheaders.
			peer1 := startIBD(t, sm, tc.totalBlocks)

			if tc.stallHeadersAfter >= 0 {
				// Stall during header download;
				// replacement sends remaining headers.
				peer2 := newSyncCandidate(t, sm,
					int32(tc.totalBlocks))
				syncStalledHeaderRecovery(
					t, sm, peer1, peer2,
					blocks, tc.stallHeadersAfter,
					tc.totalBlocks,
				)

				if tc.stallAfter >= 0 {
					peer3 := newSyncCandidate(t, sm,
						int32(tc.totalBlocks))
					syncStalledPeerRecovery(
						t, sm, peer2,
						peer3, blocks,
						tc.stallAfter,
						tc.totalBlocks,
					)
				} else {
					syncProcessBlocks(t, sm,
						peer2, blocks,
						tc.totalBlocks)
				}
			} else {
				syncSendHeaders(t, sm, peer1,
					blocks, tc.totalBlocks)

				if tc.stallAfter >= 0 {
					peer2 := newSyncCandidate(t, sm,
						int32(tc.totalBlocks))
					syncStalledPeerRecovery(
						t, sm, peer1,
						peer2, blocks,
						tc.stallAfter,
						tc.totalBlocks,
					)
				} else {
					syncProcessBlocks(t, sm,
						peer1, blocks,
						tc.totalBlocks)
				}
			}
		})
	}
}

// newSyncCandidate creates and registers a sync-candidate peer at the
// given height without triggering startSync.
func newSyncCandidate(t *testing.T, sm *SyncManager,
	height int32) *peer.Peer {

	t.Helper()

	p := peer.NewInboundPeer(&peer.Config{
		ChainParams: sm.chainParams,
	})
	p.UpdateLastBlockHeight(height)
	sm.peerStates[p] = &peerSyncState{
		syncCandidate:   true,
		requestedTxns:   make(map[chainhash.Hash]struct{}),
		requestedBlocks: make(map[chainhash.Hash]struct{}),
	}
	return p
}

// assertIBDComplete verifies that IBD finished: chain height matches
// totalBlocks, ibdMode is off, and no blocks remain in-flight.
func assertIBDComplete(t *testing.T, sm *SyncManager,
	peerState *peerSyncState, totalBlocks int) {

	t.Helper()

	best := sm.chain.BestSnapshot()
	require.Equal(t, int32(totalBlocks), best.Height)
	require.False(t, sm.ibdMode,
		"ibdMode should be off after catching up")
	require.Empty(t, sm.requestedBlocks,
		"all requested blocks should be fulfilled")
	require.Empty(t, peerState.requestedBlocks,
		"peer should have no outstanding block requests")
}

// startIBD registers a sync peer and calls startSync, verifying that IBD
// mode is activated and the peer is selected.
func startIBD(t *testing.T, sm *SyncManager,
	peerHeight int) *peer.Peer {

	t.Helper()

	syncPeer := newSyncCandidate(t, sm, int32(peerHeight))

	sm.startSync()

	require.True(t, sm.syncPeer == syncPeer,
		"syncPeer should be set after startSync")
	require.True(t, sm.ibdMode, "ibdMode should be on")
	require.False(t, sm.lastProgressTime.IsZero(),
		"lastProgressTime should be set")

	return syncPeer
}

// syncSendHeaders delivers block headers to the sync manager and verifies
// that block requests are generated.
func syncSendHeaders(t *testing.T, sm *SyncManager,
	syncPeer *peer.Peer, blocks []*btcutil.Block, totalBlocks int) {

	t.Helper()

	// Reset the progress time to a zero sentinel so the assertion below
	// verifies that handleHeadersMsg writes it without depending on the
	// system clock advancing between calls to time.Now.
	sm.lastProgressTime = time.Time{}

	headers := wire.NewMsgHeaders()
	for _, block := range blocks {
		err := headers.AddBlockHeader(&block.MsgBlock().Header)
		require.NoError(t, err)
	}

	sm.handleHeadersMsg(&headersMsg{
		headers: headers,
		peer:    syncPeer,
	})

	_, bestHeaderHeight := sm.chain.BestHeader()
	require.Equal(t, int32(totalBlocks), bestHeaderHeight)

	require.False(t, sm.lastProgressTime.IsZero(),
		"handleHeadersMsg should update lastProgressTime")

	wantRequested := make(map[chainhash.Hash]struct{}, len(blocks))
	for _, block := range blocks {
		wantRequested[*block.Hash()] = struct{}{}
	}
	require.Equal(t, wantRequested, sm.requestedBlocks)
	require.Equal(t, wantRequested, sm.peerStates[syncPeer].requestedBlocks)
}

// syncProcessBlocks feeds all blocks to handleBlockMsg and verifies that IBD
// mode remains active until the final block, at which point IBD completes.
func syncProcessBlocks(t *testing.T, sm *SyncManager, syncPeer *peer.Peer,
	blocks []*btcutil.Block, totalBlocks int) {

	t.Helper()

	peerState := sm.peerStates[syncPeer]

	for i, block := range blocks {
		sm.handleBlockMsg(&blockMsg{
			block: block,
			peer:  syncPeer,
			reply: make(chan struct{}, 1),
		})

		if i < len(blocks)-1 {
			require.True(t, sm.ibdMode,
				"ibdMode should still be on at height %d", i+1)
		}
	}

	assertIBDComplete(t, sm, peerState, totalBlocks)
}

// syncStalledPeerRecovery processes stallAfter blocks from stalledPeer,
// triggers stall detection, verifies that stalledPeer is removed and
// replacementPeer takes over, then feeds remaining blocks and verifies
// IBD completes.
func syncStalledPeerRecovery(t *testing.T, sm *SyncManager,
	stalledPeer, replacementPeer *peer.Peer,
	blocks []*btcutil.Block, stallAfter, totalBlocks int) {

	t.Helper()

	// Process the first stallAfter blocks from the stalled peer.
	for _, block := range blocks[:stallAfter] {
		sm.handleBlockMsg(&blockMsg{
			block: block,
			peer:  stalledPeer,
			reply: make(chan struct{}, 1),
		})
	}

	best := sm.chain.BestSnapshot()
	require.Equal(t, int32(stallAfter), best.Height)
	require.True(t, sm.ibdMode)

	// Trigger stall detection.
	sm.lastProgressTime = time.Now().Add(
		-(maxStallDuration + time.Minute))
	sm.handleStallSample()

	// Verify that handleStallSample called Disconnect() on the
	// stalled peer (which closes p.quit, making WaitForDisconnect
	// return immediately).
	disconnected := make(chan struct{})
	go func() {
		stalledPeer.WaitForDisconnect()
		close(disconnected)
	}()
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("Disconnect() was not called on stalled peer")
	}

	// Snapshot the stalled peer's outstanding requested blocks before
	// disconnection so we can verify they are cleaned up.
	stalledState := sm.peerStates[stalledPeer]
	stalledRequested := make([]chainhash.Hash, 0, len(stalledState.requestedBlocks))
	for hash := range stalledState.requestedBlocks {
		stalledRequested = append(stalledRequested, hash)
	}
	require.NotEmpty(t, stalledRequested,
		"stalled peer should have outstanding requested blocks")

	// In production, Disconnect() triggers handleDonePeerMsg
	// asynchronously via the peer goroutine.  Call it directly to
	// complete the removal.  Note: handleDonePeerMsg first clears the
	// stalled peer's requested blocks from the global map via
	// clearRequestedState, then updateSyncPeer → startSync immediately
	// re-requests them for the replacement peer.
	sm.handleDonePeerMsg(stalledPeer)

	_, stalledTracked := sm.peerStates[stalledPeer]
	require.False(t, stalledTracked,
		"stalled peer should be removed")
	require.True(t, sm.syncPeer == replacementPeer,
		"replacement peer should take over as sync peer")
	require.True(t, sm.ibdMode)

	// Verify that the replacement peer re-requested the exact same
	// blocks that were outstanding from the stalled peer.
	replacementState := sm.peerStates[replacementPeer]
	require.Equal(t, len(stalledRequested),
		len(replacementState.requestedBlocks),
		"replacement peer should request same number of blocks")
	for _, hash := range stalledRequested {
		_, exists := replacementState.requestedBlocks[hash]
		require.True(t, exists,
			"block %v should be requested from replacement peer",
			hash)
	}

	// Feed remaining blocks from the replacement peer.
	for _, block := range blocks[stallAfter:] {
		sm.handleBlockMsg(&blockMsg{
			block: block,
			peer:  replacementPeer,
			reply: make(chan struct{}, 1),
		})
	}

	assertIBDComplete(t, sm, replacementState, totalBlocks)
}

// syncStalledHeaderRecovery simulates a stall during header download.
// It optionally delivers headersSent headers from stalledPeer, triggers stall
// detection, verifies that stalledPeer is removed and replacementPeer takes
// over, then delivers remaining headers and verifies block requests are
// generated.  The caller is responsible for the block-download phase.
func syncStalledHeaderRecovery(t *testing.T, sm *SyncManager,
	stalledPeer, replacementPeer *peer.Peer,
	blocks []*btcutil.Block, headersSent, totalBlocks int) {

	t.Helper()

	// Deliver partial headers from the stalled peer.  When
	// headersSent is 0, this is a no-op (peer stalls immediately).
	if headersSent > 0 {
		headers := wire.NewMsgHeaders()
		for _, block := range blocks[:headersSent] {
			err := headers.AddBlockHeader(
				&block.MsgBlock().Header)
			require.NoError(t, err)
		}

		sm.handleHeadersMsg(&headersMsg{
			headers: headers,
			peer:    stalledPeer,
		})

		_, bestHeaderHeight := sm.chain.BestHeader()
		require.Equal(t, int32(headersSent), bestHeaderHeight)
	}

	// No blocks should have been requested during header download
	// since the headers haven't caught up to the peer's height yet.
	require.Empty(t, sm.requestedBlocks,
		"no blocks should be requested during header download")

	// Trigger stall detection.
	sm.lastProgressTime = time.Now().Add(
		-(maxStallDuration + time.Minute))
	sm.handleStallSample()

	// Verify that handleStallSample called Disconnect() on the
	// stalled peer.
	disconnected := make(chan struct{})
	go func() {
		stalledPeer.WaitForDisconnect()
		close(disconnected)
	}()
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("Disconnect() was not called on stalled peer")
	}

	// Complete peer removal.  handleDonePeerMsg clears state and
	// triggers startSync which selects the replacement peer.
	sm.handleDonePeerMsg(stalledPeer)

	_, stalledTracked := sm.peerStates[stalledPeer]
	require.False(t, stalledTracked,
		"stalled peer should be removed")
	require.True(t, sm.syncPeer == replacementPeer,
		"replacement peer should take over as sync peer")
	require.True(t, sm.ibdMode)

	// Deliver remaining headers from the replacement peer.  When
	// headersSent is 0, this is all headers.
	remainingHeaders := wire.NewMsgHeaders()
	for _, block := range blocks[headersSent:] {
		err := remainingHeaders.AddBlockHeader(
			&block.MsgBlock().Header)
		require.NoError(t, err)
	}
	sm.handleHeadersMsg(&headersMsg{
		headers: remainingHeaders,
		peer:    replacementPeer,
	})

	_, bestHeaderHeight := sm.chain.BestHeader()
	require.Equal(t, int32(totalBlocks), bestHeaderHeight)

	// Verify all blocks were requested from the replacement.
	wantRequested := make(map[chainhash.Hash]struct{}, len(blocks))
	for _, block := range blocks {
		wantRequested[*block.Hash()] = struct{}{}
	}
	require.Equal(t, wantRequested, sm.requestedBlocks)
	replacementState := sm.peerStates[replacementPeer]
	require.Equal(t, wantRequested, replacementState.requestedBlocks)
}

// TestStartSyncBlockFallback verifies the startSync fallback path where
// headers are already caught up but the block chain lags behind.  In this
// case startSync should skip header download and directly request blocks.
func TestStartSyncBlockFallback(t *testing.T) {
	t.Parallel()

	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	// Process headers so the header chain is at numBlocks while the
	// block chain stays at genesis.
	const numBlocks = 11
	blocks := generateTestBlocks(t, &params, numBlocks)
	for _, block := range blocks {
		_, err := sm.chain.ProcessBlockHeader(
			&block.MsgBlock().Header, blockchain.BFNone, false)
		require.NoError(t, err)
	}

	// Add a peer whose height equals the header height.
	// fetchHigherPeers(bestHeaderHeight) returns nothing because
	// the peer is not strictly higher than our headers.
	// fetchHigherPeers(bestBlockHeight=0) returns the peer.
	syncPeer := peer.NewInboundPeer(&peer.Config{})
	syncPeer.UpdateLastBlockHeight(int32(numBlocks))
	sm.peerStates[syncPeer] = &peerSyncState{
		syncCandidate:   true,
		requestedTxns:   make(map[chainhash.Hash]struct{}),
		requestedBlocks: make(map[chainhash.Hash]struct{}),
	}

	sm.startSync()

	require.NotNil(t, sm.syncPeer,
		"sync peer should be set for block download")
	require.NotEmpty(t, sm.requestedBlocks,
		"blocks should be requested via fetchHeaderBlocks")
}

// TestStallNoDisconnectAtSameHeight verifies that handleStallSample does
// not disconnect a sync peer whose advertised height equals our own.
func TestStallNoDisconnectAtSameHeight(t *testing.T) {
	t.Parallel()

	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	p := peer.NewInboundPeer(&peer.Config{})
	p.UpdateLastBlockHeight(0) // Same height as our genesis chain.
	sm.peerStates[p] = &peerSyncState{}
	sm.syncPeer = p
	sm.ibdMode = true
	sm.lastProgressTime = time.Now().Add(
		-(maxStallDuration + time.Minute))

	sm.handleStallSample()

	_, tracked := sm.peerStates[p]
	require.True(t, tracked,
		"peer at same height should not be disconnected")
	require.Nil(t, sm.syncPeer,
		"we should have nil syncPeer after handleStallSample")
}

// TestStartSyncChainCurrent verifies that startSync does not set syncPeer
// or ibdMode when the chain is current and no peer is strictly higher.
// isInIBDMode sees IsCurrent()==true with no higher peers, returns false,
// and startSync exits immediately.
func TestStartSyncChainCurrent(t *testing.T) {
	t.Parallel()

	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	// Mine a single block with a recent timestamp so
	// IsCurrent() returns true.
	cb := createTestCoinbase(1, &params)
	header := wire.BlockHeader{
		// Regtest enforces the BIP34/65/66 version floor from height 1.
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

	// Peer at our height — not higher.
	newSyncCandidate(t, sm, 1)

	sm.startSync()

	require.Nil(t, sm.syncPeer,
		"syncPeer should not be set when chain is already current")
	require.False(t, sm.ibdMode,
		"ibdMode should not be activated when chain is already current")
}

// TestLostSyncPeerNearTip verifies that losing the sync peer near the tip
// leaves announcements from the remaining peers eligible for download.
func TestLostSyncPeerNearTip(t *testing.T) {
	t.Parallel()

	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	coinbase1 := createTestCoinbase(1, &params)
	header1 := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: coinbase1.TxHash(),
		Timestamp:  time.Now().Truncate(time.Second),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header1, &params))
	block1 := btcutil.NewBlock(&wire.MsgBlock{
		Header:       header1,
		Transactions: []*wire.MsgTx{coinbase1},
	})
	_, _, err := sm.chain.ProcessBlock(block1, blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, sm.chain.IsCurrent())

	coinbase2 := createTestCoinbase(2, &params)
	header2 := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *block1.Hash(),
		MerkleRoot: coinbase2.TxHash(),
		Timestamp:  header1.Timestamp.Add(time.Minute),
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header2, &params))
	block2 := btcutil.NewBlock(&wire.MsgBlock{
		Header:       header2,
		Transactions: []*wire.MsgTx{coinbase2},
	})

	disconnectedPeer := newSyncCandidate(t, sm, 1)
	remainingPeer := newSyncCandidate(t, sm, 1)
	sm.syncPeer = disconnectedPeer
	sm.ibdMode = true

	sm.handleDonePeerMsg(disconnectedPeer)

	require.Nil(t, sm.syncPeer)
	require.False(t, sm.ibdMode)

	blockHash := block2.Hash()
	inv := wire.NewMsgInvSizeHint(1)
	err = inv.AddInvVect(wire.NewInvVect(
		wire.InvTypeWitnessBlock, blockHash,
	))
	require.NoError(t, err)
	sm.handleInvMsg(&invMsg{peer: remainingPeer, inv: inv})

	require.Contains(t, sm.requestedBlocks, *blockHash,
		"the remaining peer's announcement should be requested")
}

// TestPropertyLostSyncPeerRecovers is the property-based companion to
// TestLostSyncPeerNearTip. For any chain height, any set of remaining peer
// heights, and any subsequent new-block announcement, losing the sync peer
// with IBD enabled must never leave the manager ignoring announcements:
// either a strictly higher peer is promoted to sync peer and re-enters IBD, or
// the sync state resets so that the announcement from any remaining peer is
// requested.
func TestPropertyLostSyncPeerRecovers(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		// Keep runtimes modest: a full chain setup with proof-of-work
		// solving per generated case.
		chainHeight := rapid.IntRange(1, 3*minInFlightBlocks+1).Draw(rt, "chainHeight")
		numPeers := rapid.IntRange(1, 4).Draw(rt, "numPeers")
		// Remaining peers sit within a small window of the chain tip:
		// equal or one ahead, which is the near-tip regime from the
		// issue report.
		peerHeightDeltas := rapid.SliceOfN(
			rapid.IntRange(0, 1), numPeers, numPeers,
		).Draw(rt, "peerHeightDeltas")

		params := chaincfg.RegressionNetParams
		params.Checkpoints = nil

		sm, tearDown := makeMockSyncManager(t, &params)
		defer tearDown()

		blocks := generateTestBlocks(t, &params, chainHeight)
		for _, block := range blocks {
			_, _, err := sm.chain.ProcessBlock(
				block, blockchain.BFNone)
			require.NoError(t, err)
		}

		// The next block to be announced, built on the tip but never
		// processed so the manager does not already know it.
		nextBlock := extendTestBlocks(t, &params, blocks, 1)[0]
		nextHash := nextBlock.Hash()

		// A sync peer at or above the tip with IBD enabled, plus the
		// remaining peers the chain will hear announcements from.
		syncPeer := newSyncCandidate(t, sm, int32(chainHeight))
		var remainingPeers []*peer.Peer
		for _, delta := range peerHeightDeltas {
			remainingPeers = append(remainingPeers, newSyncCandidate(t, sm,
				int32(chainHeight)+int32(delta)))
		}
		sm.syncPeer = syncPeer
		sm.ibdMode = true

		sm.handleDonePeerMsg(syncPeer)

		// The invariant: no dead state. Either a replacement was
		// promoted (re-entering IBD against a strictly higher peer), or
		// the sync state was fully reset.
		if sm.syncPeer != nil {
			require.True(t, sm.ibdMode,
				"a promoted sync peer implies IBD mode")
		} else {
			require.False(t, sm.ibdMode,
				"no sync peer implies IBD mode must be cleared")
		}

		// End-to-end recovery must hold on either branch. When the sync
		// state was reset, the new-block announcement from any remaining
		// peer must be requested directly. When a strictly higher peer was
		// promoted and IBD re-entered, the header-first path applies
		// instead: the promoted peer delivers the header, and the block
		// is then requested from it.
		if !sm.ibdMode {
			inv := wire.NewMsgInvSizeHint(1)
			err := inv.AddInvVect(wire.NewInvVect(
				wire.InvTypeWitnessBlock, nextHash,
			))
			require.NoError(t, err)
			announcer := remainingPeers[rapid.IntRange(0, len(remainingPeers)-1).Draw(rt, "announcerIdx")]
			sm.handleInvMsg(&invMsg{peer: announcer, inv: inv})
			require.Contains(t, sm.requestedBlocks, *nextHash,
				"announcement after losing the sync peer must be requested")
			return
		}

		// IBD re-entered with a promoted sync peer: deliver the header
		// through it and verify the block is requested.
		require.NotNil(t, sm.syncPeer)
		headers := wire.NewMsgHeaders()
		err := headers.AddBlockHeader(&nextBlock.MsgBlock().Header)
		require.NoError(t, err)
		sm.handleHeadersMsg(&headersMsg{
			headers: headers, peer: sm.syncPeer,
		})
		require.Contains(t, sm.requestedBlocks, *nextHash,
			"block must be requested after header delivery recovers")
	})
}

// syncEvent is one step of the generated event schedule replayed against
// the sync manager by TestPropertySyncStateTransition. The integer values
// match the range drawn by the property (0-4) so a drawn event maps
// directly onto a named case.
type syncEvent int

const (
	eventDeliverHeaders syncEvent = iota
	eventDeliverBlock
	eventSyncPeerStalls
	eventSyncPeerLost
	eventNewPeer
)

// TestPropertySyncStateTransition is a stateful property over the whole
// header-first sync state machine. A generated schedule of events -- new
// peers connecting at arbitrary heights, headers arriving from the sync
// peer, blocks arriving, stalls, and sync-peer disconnects -- is replayed
// against the manager, and the invariant below is asserted after every
// event: the (syncPeer, ibdMode) pair never takes the dead combination
// (nil, true), and any announced block the chain does not know is either
// already requested or gets requested once the dead combination is absent.
// Property: for all event sequences, the manager never ignores a new-block
// announcement indefinitely.
func TestPropertySyncStateTransition(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		totalBlocks := rapid.IntRange(1, 2*minInFlightBlocks+2).Draw(rt, "totalBlocks")

		params := chaincfg.RegressionNetParams
		params.Checkpoints = nil

		sm, tearDown := makeMockSyncManager(t, &params)
		defer tearDown()

		blocks := generateTestBlocks(t, &params, totalBlocks)

		// State tracked by the property driver.
		headersDelivered := 0
		blocksProcessed := 0
		var peers []*peer.Peer // live, registered sync candidates

		newPeer := func(height int32) *peer.Peer {
			p := newSyncCandidate(t, sm, height)
			peers = append(peers, p)
			return p
		}

		// Kick off IBD with an initial peer at the full height.
		initial := newPeer(int32(totalBlocks))
		sm.startSync()
		require.True(t, sm.ibdMode)
		require.Equal(t, initial, sm.syncPeer)

		maxEvents := 6*totalBlocks + 20
		numEvents := rapid.IntRange(1, maxEvents).Draw(rt, "numEvents")
		for i := 0; i < numEvents; i++ {
			// While IBD is active and headers remain, the only
			// sensible events are headers, blocks, stalls, and peer
			// loss; once headers are exhausted, blocks and stalls
			// dominate. Drawing from the full range regardless keeps
			// the schedule adversarial.
			event := rapid.IntRange(0, 4).Draw(rt, "event")
			switch syncEvent(event) {
			// The sync peer delivers the next batch of headers.
			case eventDeliverHeaders:
				if sm.syncPeer == nil || headersDelivered >= totalBlocks {
					continue
				}

				batch := rapid.IntRange(
					1, totalBlocks-headersDelivered,
				).Draw(rt, "headerBatch")

				headers := wire.NewMsgHeaders()
				for _, block := range blocks[headersDelivered : headersDelivered+batch] {
					err := headers.AddBlockHeader(
						&block.MsgBlock().Header)
					require.NoError(t, err)
				}

				sm.handleHeadersMsg(&headersMsg{
					headers: headers, peer: sm.syncPeer})
				headersDelivered += batch

			// The sync peer delivers one of the blocks requested
			// from it.
			case eventDeliverBlock:
				if sm.syncPeer == nil {
					continue
				}

				// Only deliver blocks that were actually
				// requested by this peer; unrequested blocks
				// would be rejected as misbehavior.
				state := sm.peerStates[sm.syncPeer]
				if blocksProcessed >= totalBlocks ||
					len(state.requestedBlocks) == 0 {
					continue
				}

				// Pick the lowest requested block so parents
				// are always processed first.
				var deliver *btcutil.Block
				for _, b := range blocks[blocksProcessed:] {
					if _, ok := state.requestedBlocks[*b.Hash()]; ok {
						deliver = b
						break
					}
				}
				if deliver == nil {
					continue
				}

				sm.handleBlockMsg(&blockMsg{
					block: deliver, peer: sm.syncPeer,
					reply: make(chan struct{}, 1),
				})
				blocksProcessed++

			// The sync peer stops making progress and the stall
			// handler fires.
			case eventSyncPeerStalls:
				if sm.syncPeer == nil {
					continue
				}

				sm.lastProgressTime = time.Now().Add(
					-(maxStallDuration + time.Minute))
				sm.handleStallSample()

			// The sync peer disconnects.
			case eventSyncPeerLost:
				if sm.syncPeer == nil {
					continue
				}

				lost := sm.syncPeer
				sm.handleDonePeerMsg(lost)
				for j, p := range peers {
					if p == lost {
						peers = append(peers[:j], peers[j+1:]...)
						break
					}
				}

			// A new candidate peer connects at an arbitrary
			// height.
			case eventNewPeer:
				height := int32(rapid.IntRange(
					0, totalBlocks).Draw(rt, "newPeerHeight"))
				newPeer(height)

				if sm.syncPeer == nil {
					// A new candidate arriving while there is no
					// sync peer mirrors handleNewPeerMsg.
					sm.startSync()
				}
			}

			// The invariant: the dead state (nil sync peer with IBD
			// enabled) must never hold after any event. It is the
			// state in which handleInvMsg drops every announcement.
			require.False(t, sm.syncPeer == nil && sm.ibdMode,
				"dead state: no sync peer but IBD mode still enabled")

			// A stalled sync peer that was disconnected by
			// handleStallSample is replaced by updateSyncPeer, but
			// its state remains registered until handleDonePeerMsg
			// runs (as the server would deliver it in production),
			// so complete the removal here as well.
			if sm.syncPeer != nil && !sm.syncPeer.Connected() {
				lost := sm.syncPeer
				sm.handleDonePeerMsg(lost)
				for j, p := range peers {
					if p == lost {
						peers = append(peers[:j], peers[j+1:]...)
						break
					}
				}
			}
		}

		// Final property: after the generated schedule, whichever
		// peer the manager ends up hearing an announcement from, the
		// unknown block must end up requested -- provided the manager
		// is not still mid-IBD (where announcements are legitimately
		// ignored until the download completes).
		if len(peers) == 0 {
			return
		}
		if sm.syncPeer == nil {
			require.False(t, sm.ibdMode)
		}

		// Announce the next block after everything processed. If
		// IBD is still active with a live sync peer, the manager is
		// legitimately ignoring announcements, so only assert when
		// the dead-state invariant is the thing at risk.
		if !sm.ibdMode && blocksProcessed < totalBlocks {
			next := blocks[blocksProcessed]
			inv := wire.NewMsgInvSizeHint(1)
			err := inv.AddInvVect(wire.NewInvVect(
				wire.InvTypeWitnessBlock, next.Hash(),
			))
			require.NoError(t, err)
			announcer := peers[rapid.IntRange(0, len(peers)-1).Draw(rt, "finalAnnouncerIdx")]
			sm.handleInvMsg(&invMsg{peer: announcer, inv: inv})
			require.Contains(t, sm.requestedBlocks, *next.Hash(),
				"announcement must be requested once not in IBD")
		}
	})
}

// extendTestBlocks extends a chain of test blocks with count additional
// blocks, continuing the timestamp and proof-of-work sequence. The new
// blocks are not processed by any chain instance.
func extendTestBlocks(t *testing.T, params *chaincfg.Params,
	blocks []*btcutil.Block, count int) []*btcutil.Block {

	t.Helper()

	require.NotEmpty(t, blocks, "cannot extend an empty chain")

	prev := blocks[len(blocks)-1]
	prevHash := prev.Hash()
	prevTime := prev.MsgBlock().Header.Timestamp

	extended := make([]*btcutil.Block, 0, count)
	for h := len(blocks) + 1; h <= len(blocks)+count; h++ {
		cb := createTestCoinbase(int32(h), params)
		merkleRoot := cb.TxHash()

		header := wire.BlockHeader{
			Version:    4,
			PrevBlock:  *prevHash,
			MerkleRoot: merkleRoot,
			Timestamp:  prevTime.Add(time.Minute),
			Bits:       params.PowLimitBits,
		}
		require.True(t, solveTestBlock(&header, params),
			"failed to solve block at height %d", h)

		msgBlock := &wire.MsgBlock{
			Header:       header,
			Transactions: []*wire.MsgTx{cb},
		}
		block := btcutil.NewBlock(msgBlock)
		extended = append(extended, block)

		bh := block.Hash()
		prevHash = bh
		prevTime = header.Timestamp
	}

	return extended
}

// TestIsSyncCandidateRegtest verifies that isSyncCandidate accepts peers
// on regtest and simnet based on their service flags.
func TestIsSyncCandidateRegtest(t *testing.T) {
	t.Parallel()

	params := chaincfg.RegressionNetParams
	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()

	tests := []struct {
		name      string
		flags     wire.ServiceFlag
		lastBlock int32
		want      bool
	}{
		{
			name:  "just node network",
			flags: wire.SFNodeNetwork,
			want:  true,
		},
		{
			name:  "just limited network",
			flags: wire.SFNodeNetworkLimited,
			want:  true,
		},
		{
			name:      "limited network with block ahead",
			flags:     wire.SFNodeNetworkLimited,
			lastBlock: wire.NodeNetworkLimitedBlockThreshold + 1,
			want:      false,
		},
		{
			name:  "node network and limited node network",
			flags: wire.SFNodeNetwork | wire.SFNodeNetworkLimited,
			want:  true,
		},
		{
			name:  "no flags",
			flags: 0,
			want:  false,
		},
		{
			name:  "different flag",
			flags: wire.SFNodeBloom,
			want:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := peer.NewInboundPeer(&peer.Config{
				ChainParams: sm.chainParams,
				Services:    tc.flags,
			})
			p.UpdateLastBlockHeight(tc.lastBlock)

			got := sm.isSyncCandidate(p)
			require.Equal(t, tc.want, got)
		})
	}
}

// mockPeerNotifier wraps noopPeerNotifier with testify mock assertions for
// TransactionConfirmed during sync-manager block connection tests.
type mockPeerNotifier struct {
	noopPeerNotifier
	mock.Mock
}

// TransactionConfirmed records a TransactionConfirmed invocation on the mock.
func (m *mockPeerNotifier) TransactionConfirmed(tx *btcutil.Tx) {
	m.Called(tx)
}

// setupMempoolSyncManager constructs a SyncManager wired to a real blockchain,
// mempool, and fee estimator for notification tests.
func setupMempoolSyncManager(t *testing.T, params *chaincfg.Params,
	notifier PeerNotifier) (*SyncManager, *blockchain.BlockChain,
	*mempool.TxPool, *mempool.FeeEstimator, func()) {

	t.Helper()

	chain, tearDown, err := chainSetup(t, params)
	require.NoError(t, err)

	feeEstimator := mempool.NewFeeEstimator(
		mempool.DefaultEstimateFeeMaxRollback,
		mempool.DefaultEstimateFeeMinRegisteredBlocks,
	)
	txMemPool := mempool.New(&mempool.Config{
		Policy: mempool.Policy{
			AcceptNonStd:      true,
			MaxTxVersion:      2,
			MaxSigOpCostPerTx: blockchain.MaxBlockSigOpsCost / 4,
		},
		ChainParams:   params,
		FetchUtxoView: chain.FetchUtxoView,
		BestHeight: func() int32 {
			return chain.BestSnapshot().Height
		},
		MedianTimePast: func() time.Time {
			return chain.BestSnapshot().MedianTime
		},
		CalcSequenceLock: func(tx *btcutil.Tx,
			view *blockchain.UtxoViewpoint) (
			*blockchain.SequenceLock, error) {

			return chain.CalcSequenceLock(tx, view, true)
		},
		IsDeploymentActive: chain.IsDeploymentActive,
		SigCache:           txscript.NewSigCache(1000),
		FeeEstimator:       feeEstimator,
	})

	sm, err := New(&Config{
		PeerNotifier: notifier,
		Chain:        chain,
		TxMemPool:    txMemPool,
		ChainParams:  params,
		FeeEstimator: feeEstimator,
	})
	require.NoError(t, err)

	return sm, chain, txMemPool, feeEstimator, tearDown
}

// buildMaturedBlockWithTx mines a regtest block at the given height containing
// the block's coinbase followed by any extra transactions, solved against
// prevHash and ts.
func buildMaturedBlockWithTx(t *testing.T, height int32,
	prevHash *chainhash.Hash, ts time.Time, params *chaincfg.Params,
	extraTxs ...*wire.MsgTx) *btcutil.Block {

	t.Helper()

	cb := createTestCoinbase(height, params)
	txs := make([]*wire.MsgTx, 0, 1+len(extraTxs))
	txs = append(txs, cb)
	txs = append(txs, extraTxs...)

	utilTxs := make([]*btcutil.Tx, len(txs))
	for i, tx := range txs {
		utilTxs[i] = btcutil.NewTx(tx)
	}
	merkleRoot := blockchain.CalcMerkleRoot(utilTxs, false)

	header := wire.BlockHeader{
		Version:    4,
		PrevBlock:  *prevHash,
		MerkleRoot: merkleRoot,
		Timestamp:  ts,
		Bits:       params.PowLimitBits,
	}
	require.True(t, solveTestBlock(&header, params))

	return btcutil.NewBlock(&wire.MsgBlock{
		Header:       header,
		Transactions: txs,
	})
}

// setupMaturedSpendChain matures a coinbase in block 1 through maturity+1 and
// constructs a padded (>65 stripped bytes) spend tx spending that coinbase.
func setupMaturedSpendChain(t *testing.T, chain *blockchain.BlockChain,
	params *chaincfg.Params,
	baseTime time.Time) (*chainhash.Hash, *wire.MsgTx) {

	t.Helper()

	maturity := int32(params.CoinbaseMaturity)
	prevHash := *params.GenesisHash
	var cb1 *wire.MsgTx
	for h := int32(1); h <= maturity+1; h++ {
		blk := buildMaturedBlockWithTx(
			t, h, &prevHash,
			baseTime.Add(time.Duration(h)*time.Second), params,
		)
		if h == 1 {
			cb1 = blk.Transactions()[0].MsgTx()
		}
		_, _, err := chain.ProcessBlock(blk, blockchain.BFNone)
		require.NoError(t, err)
		prevHash = *blk.Hash()
	}

	// Pad PkScript so spendTx exceeds mempool.MinStandardTxNonWitnessSize
	// (65 bytes) and NTBlockDisconnected can reinsert it into txMemPool.
	padScript := make([]byte, 25)
	padScript[0] = txscript.OP_TRUE

	spendTx := wire.NewMsgTx(wire.TxVersion)
	spendTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  cb1.TxHash(),
			Index: 0,
		},
		Sequence: wire.MaxTxInSequenceNum,
	})
	spendTx.AddTxOut(&wire.TxOut{
		Value:    cb1.TxOut[0].Value - 10_000,
		PkScript: padScript,
	})

	return &prevHash, spendTx
}

// TestNTBlockConnectedUpdatesNonEmptyMempoolWhileNotCurrent verifies that
// connecting a replacement block during a multi-block reorg while !sm.current()
// evicts transactions reinserted by NTBlockDisconnected, while keeping fee
// estimation disabled until caught up.
func TestNTBlockConnectedUpdatesNonEmptyMempoolWhileNotCurrent(t *testing.T) {
	t.Parallel()

	// Arrange: Build a regtest chain past coinbase maturity with recent
	// timestamps so chain.IsCurrent() is true, and prepare a valid
	// non-coinbase transaction spending block 1's matured coinbase.
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	sm, chain, txMemPool, feeEstimator, tearDown := setupMempoolSyncManager(
		t, &params, noopPeerNotifier{},
	)
	defer tearDown()

	maturity := int32(params.CoinbaseMaturity)
	baseTime := time.Now().Truncate(time.Second).Add(
		-time.Duration(maturity+20) * time.Second,
	)
	prevHash, spendTx := setupMaturedSpendChain(t, chain, &params, baseTime)
	txHash := btcutil.NewTx(spendTx).Hash()

	// Confirm spendTx on the initial branch while synced so the transaction
	// resides on chain with an empty mempool.
	branchA := buildMaturedBlockWithTx(
		t, maturity+2, prevHash,
		baseTime.Add(time.Duration(maturity+2)*time.Second),
		&params, spendTx,
	)
	_, _, err := chain.ProcessBlock(branchA, blockchain.BFNone)
	require.NoError(t, err)
	require.True(t, txMemPool.IsEmpty())
	feeHeightBeforeSync := feeEstimator.LastKnownHeight()

	// Build a longer competing branch that also mines spendTx at maturity+2
	// so reorganizing to it disconnects branchA (reinserting spendTx into
	// txMemPool) and connects branchB1 then branchB2.
	branchB1 := buildMaturedBlockWithTx(
		t, maturity+2, prevHash,
		baseTime.Add(time.Duration(maturity+3)*time.Second),
		&params, spendTx,
	)
	branchB2 := buildMaturedBlockWithTx(
		t, maturity+3, branchB1.Hash(),
		baseTime.Add(time.Duration(maturity+4)*time.Second),
		&params,
	)

	// Mark a syncPeer strictly ahead of both branch heights so
	// sm.current() remains false throughout the reorganization.
	sm.syncPeer = newSyncCandidate(t, sm, maturity+10)
	require.False(t, sm.current())

	// The sync manager processes each notification before this observer.
	var reinserted, removedOnConnect bool
	chain.Subscribe(func(n *blockchain.Notification) {
		switch n.Type {
		case blockchain.NTBlockDisconnected:
			if *n.Data.(*btcutil.Block).Hash() == *branchA.Hash() {
				reinserted = txMemPool.IsTransactionInPool(
					txHash,
				)
			}
		case blockchain.NTBlockConnected:
			if *n.Data.(*btcutil.Block).Hash() == *branchB1.Hash() {
				removedOnConnect = !txMemPool.HaveTransaction(
					txHash,
				)
			}
		}
	})

	// Act: Process the competing fork blocks to trigger a real multi-block
	// chain reorganization while !sm.current() is true.
	_, _, err = chain.ProcessBlock(branchB1, blockchain.BFNone)
	require.NoError(t, err)
	_, _, err = chain.ProcessBlock(branchB2, blockchain.BFNone)
	require.NoError(t, err)

	require.True(t, reinserted)
	require.True(t, removedOnConnect)

	// Assert: Confirmed spendTx is evicted from txMemPool even though
	// sm.current() is false, while feeEstimator rolls back branchA to
	// maturity+1 and skips registering branchB1/branchB2.
	require.False(t, sm.current())
	require.True(t, txMemPool.IsEmpty())
	require.False(t, txMemPool.HaveTransaction(txHash))
	require.Equal(t, feeHeightBeforeSync-1, feeEstimator.LastKnownHeight())
}

// TestNTBlockConnectedSkipsEmptyMempoolFastPath verifies that an empty mempool
// during non-current catch-up skips both mempool cleanup peer notifications
// for non-coinbase transactions and fee estimator updates.
func TestNTBlockConnectedSkipsEmptyMempoolFastPath(t *testing.T) {
	t.Parallel()

	// Arrange: Build a matured coinbase chain while synced, then set a sync
	// candidate ahead of the next block so sm.current() is false when a
	// block carrying a non-coinbase tx connects with an empty mempool.
	params := chaincfg.RegressionNetParams
	params.Checkpoints = nil
	notifier := &mockPeerNotifier{}
	t.Cleanup(func() {
		notifier.AssertExpectations(t)
	})
	sm, chain, txMemPool, feeEstimator, tearDown := setupMempoolSyncManager(
		t, &params, notifier,
	)
	defer tearDown()

	maturity := int32(params.CoinbaseMaturity)
	baseTime := time.Now().Truncate(time.Second).Add(
		-time.Duration(maturity+20) * time.Second,
	)
	prevHash, spendTx := setupMaturedSpendChain(t, chain, &params, baseTime)

	sm.syncPeer = newSyncCandidate(t, sm, maturity+10)
	require.False(t, sm.current())
	require.True(t, txMemPool.IsEmpty())
	feeHeightBefore := feeEstimator.LastKnownHeight()

	block := buildMaturedBlockWithTx(
		t, maturity+2, prevHash,
		baseTime.Add(time.Duration(maturity+2)*time.Second), &params,
		spendTx,
	)

	// Act: Connect the non-coinbase block while non-current with an empty
	// mempool.
	_, _, err := chain.ProcessBlock(block, blockchain.BFNone)
	require.NoError(t, err)

	// Assert: Mempool cleanup (TransactionConfirmed) and feeEstimator
	// updates are both skipped on the empty-mempool IBD fast path.
	require.False(t, sm.current())
	require.True(t, txMemPool.IsEmpty())
	require.Equal(t, feeHeightBefore, feeEstimator.LastKnownHeight())
}
