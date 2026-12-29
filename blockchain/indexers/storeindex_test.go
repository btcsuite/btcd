// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexstore"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// scriptPool returns scripts of all kinds, and the addresses in them.
func scriptPool(t *testing.T, rng *rand.Rand, params *chaincfg.Params) ([][]byte,
	[]address.Address) {

	var (
		scripts [][]byte
		addrs   []address.Address
	)
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}

		return b
	}
	add := func(addr address.Address, err error) {
		require.NoError(t, err)
		script, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)
		scripts = append(scripts, script)
		addrs = append(addrs, addr)
	}
	for range 6 {
		// The first three have the same hash, but are not the same address.
		hash := random(20)
		add(address.NewAddressPubKeyHash(hash, params))
		add(address.NewAddressScriptHashFromHash(hash, params))
		add(address.NewAddressWitnessPubKeyHash(hash, params))
		program := random(32)
		add(address.NewAddressWitnessScriptHash(program, params))
		add(address.NewAddressTaproot(program, params))

		// The hash of a public key leads to the same transactions as the
		// key.
		priv, _ := btcec.PrivKeyFromBytes(random(32))
		var keys []*address.AddressPubKey
		for _, raw := range [][]byte{
			priv.PubKey().SerializeCompressed(),
			priv.PubKey().SerializeUncompressed(),
		} {
			key, err := address.NewAddressPubKey(raw, params)
			add(key, err)
			add(key.AddressPubKeyHash(), nil)
			keys = append(keys, key)
		}
		multi, err := txscript.MultiSigScript(keys, 1)
		require.NoError(t, err)
		scripts = append(scripts, multi)

		// These look like others, or have no address.
		scripts = append(scripts, random(rng.IntN(40)), nil,
			append([]byte{txscript.OP_RETURN, 20}, random(20)...),
			append([]byte{txscript.OP_2, 32}, random(32)...),
			append([]byte{33, 2}, append(random(32),
				txscript.OP_CHECKSIG)...),
			append([]byte{txscript.OP_1, 20}, random(20)...))
	}

	return scripts, addrs
}

// TestStoreIndex adds and removes random blocks and compares the store with the two
// indexes in the database.
func TestStoreIndex(t *testing.T) {
	for seed := range uint64(8) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			testStoreIndex(t, seed)
		})
	}
}

func testStoreIndex(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 2))
	params := &chaincfg.MainNetParams
	dir := t.TempDir()
	db, err := database.Create("ffldb", filepath.Join(dir, "db"), params.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	oldTx, oldAddr := NewTxIndex(db), NewAddrIndex(db, params)
	store := NewStoreIndex(filepath.Join(dir, "idx"), db, params, true, nil)
	opts := indexstore.DefaultOptions()
	opts.Policy.ChunkBlocks, opts.Policy.ChunkEntries = 3, 20
	opts.Policy.KeepBlocks = 4
	require.NoError(t, store.open(opts))
	defer func() { require.NoError(t, store.Close()) }()
	newTx, newAddr := NewStoreTxIndex(store), NewStoreAddrIndex(store)
	require.NoError(t, db.Update(func(dbTx database.Tx) error {
		require.NoError(t, oldTx.Create(dbTx))
		return oldAddr.Create(dbTx)
	}))

	type step struct {
		block *btcutil.Block
		spent []blockchain.SpentTxOut
	}
	var (
		chain          []step
		scripts, addrs = scriptPool(t, rng, params)
		script         = func() []byte {
			return scripts[rng.IntN(1+rng.IntN(len(scripts)))]
		}
		gone []chainhash.Hash
	)
	push := func() {
		msg := wire.NewMsgBlock(&wire.BlockHeader{Nonce: rng.Uint32()})
		if len(chain) > 0 {
			msg.Header.PrevBlock = *chain[len(chain)-1].block.Hash()
		}
		var spent []blockchain.SpentTxOut
		for i := range 1 + rng.IntN(40) {
			tx := wire.NewMsgTx(2)
			for range 1 + rng.IntN(3) {
				in := wire.NewTxIn(&wire.OutPoint{
					Index: rng.Uint32(),
				}, nil, nil)
				if rng.IntN(2) == 0 {
					in.Witness = wire.TxWitness{{1, 2, 3}}
				}
				tx.AddTxIn(in)
				if i > 0 {
					spent = append(spent, blockchain.SpentTxOut{
						PkScript: script(),
					})
				}
			}
			for range 1 + rng.IntN(3) {
				tx.AddTxOut(wire.NewTxOut(5, script()))
			}
			require.NoError(t, msg.AddTransaction(tx))
		}
		block := btcutil.NewBlock(msg)
		block.SetHeight(int32(len(chain)))
		require.NoError(t, db.Update(func(dbTx database.Tx) error {
			require.NoError(t, dbTx.StoreBlock(block))
			require.NoError(t, oldTx.ConnectBlock(dbTx, block, spent))
			require.NoError(t, oldAddr.ConnectBlock(dbTx, block, spent))
			if len(chain) == 0 {
				b, err := StoreBlock(store.store.Salt(), params,
					block, spent, true)
				require.NoError(t, err)
				p, err := store.store.Prepare(b)
				require.NoError(t, err)

				return store.store.Connect(p)
			}

			return store.ConnectBlock(dbTx, block, spent)
		}))
		chain = append(chain, step{block, spent})
	}
	pop := func() {
		s := chain[len(chain)-1]
		require.NoError(t, db.Update(func(dbTx database.Tx) error {
			// The store doesn't need the spent outputs.
			require.NoError(t, store.DisconnectBlock(dbTx, s.block, nil))
			require.NoError(t, oldAddr.DisconnectBlock(
				dbTx, s.block, s.spent))

			return oldTx.DisconnectBlock(dbTx, s.block, s.spent)
		}))
		for _, tx := range s.block.Transactions() {
			gone = append(gone, *tx.Hash())
		}
		chain = chain[:len(chain)-1]
	}
	compare := func() {
		ids := slices.Clone(gone)
		for _, s := range chain {
			for _, tx := range s.block.Transactions() {
				ids = append(ids, *tx.Hash())
			}
		}
		for i := range ids {
			want, err := oldTx.TxBlockRegion(&ids[i])
			require.NoError(t, err)
			got, err := newTx.TxBlockRegion(&ids[i])
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
		for _, addr := range addrs {
			skip, count := rng.Uint32N(30), rng.Uint32N(200)
			reverse := rng.IntN(2) == 0
			want, wantSkipped, err := oldAddr.TxRegionsForAddress(
				nil, addr, skip, count, reverse)
			require.NoError(t, err)
			got, skipped, err := newAddr.TxRegionsForAddress(
				nil, addr, skip, count, reverse)
			require.NoError(t, err)
			require.Len(t, got, len(want))
			require.Equal(t, wantSkipped, skipped)
			require.True(t, len(want) == 0 ||
				reflect.DeepEqual(want, got))
		}

		// A script is also found by its hash, and only that script.
		lists := map[string][]database.BlockRegion{}
		for _, s := range chain {
			raw, err := s.block.Bytes()
			require.NoError(t, err)
			starts, err := indexstore.TxStarts(raw)
			require.NoError(t, err)
			spent := s.spent
			ends := append(slices.Clone(starts[1:]), uint32(len(raw)))
			for i, tx := range s.block.Transactions() {
				region := database.BlockRegion{
					Hash:   s.block.Hash(),
					Offset: starts[i],
					Len:    ends[i] - starts[i],
				}
				involved := map[string]bool{}
				if i > 0 {
					n := len(tx.MsgTx().TxIn)
					for _, out := range spent[:n] {
						involved[string(out.PkScript)] = true
					}
					spent = spent[n:]
				}
				for _, out := range tx.MsgTx().TxOut {
					involved[string(out.PkScript)] = true
				}
				for script := range involved {
					lists[script] = append(
						lists[script], region,
					)
				}
			}
		}
		snap, err := store.store.Snapshot()
		require.NoError(t, err)
		defer snap.Release()
		for _, script := range scripts {
			want := lists[string(script)]
			if len(script) > 0 && script[0] == txscript.OP_RETURN {
				want = nil
			}
			hash := sha256.Sum256(script)
			txs, _, err := snap.AddrTxs(
				store.store.Salt().AddrHash(hash[:]), 0,
				1<<30, false,
			)
			require.NoError(t, err)
			require.Len(t, txs, len(want), "script %x", script)
			require.NoError(t, db.View(func(dbTx database.Tx) error {
				for i := range txs {
					at, _, err := txs[i].Resolve(
						fetcher(dbTx),
					)
					require.NoError(t, err)
					require.Equal(t, want[i],
						database.BlockRegion{
							Hash:   &at.Block,
							Offset: at.Off,
							Len:    at.Len,
						})
				}

				return nil
			}))
		}
	}
	for range 60 {
		push()
		if rng.IntN(6) == 0 {
			for range rng.IntN(min(len(chain), 12)) {
				pop()
			}
		}
		if rng.IntN(15) == 0 {
			compare()
		}
	}
	compare()
}

// TestScriptKeys checks what changed and random scripts are listed under. Each
// address of a script must lead to it, and there must be nothing else.
func TestScriptKeys(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	params := &chaincfg.MainNetParams
	scripts, _ := scriptPool(t, rng, params)
	for i := range 200_000 {
		script := slices.Clone(scripts[i%len(scripts)])
		if i >= len(scripts) && len(script) > 0 {
			for range 1 + rng.IntN(2) {
				script[rng.IntN(len(script))] = byte(rng.Uint32())
			}
			if rng.IntN(4) == 0 {
				script = script[:rng.IntN(len(script))]
			}
		}
		var got []string
		scriptKeys(script, params, func(key []byte) {
			got = append(got, string(key))
		})
		if len(script) > 0 && script[0] == txscript.OP_RETURN {
			require.Empty(t, got)
			continue
		}
		hash := sha256.Sum256(script)
		require.NotEmpty(t, got)
		require.Equal(t, string(hash[:]), got[0])

		var names []string
		_, addrs, _, err := txscript.ExtractPkScriptAddrs(script, params)
		if err != nil {
			addrs = nil
		}
		for _, addr := range addrs {
			keys, err := addrKeys(addr)
			if err != nil {
				continue
			}

			// The address pays to the script, or the script is
			// listed under its name.
			if string(keys[0]) == got[0] {
				require.Len(t, got, 1, "script %x", script)
				continue
			}
			require.Len(t, keys, 2, "script %x", script)
			names = append(names, string(keys[1]))
		}
		require.Equal(t, names, append([]string(nil), got[1:]...),
			"script %x", script)
	}
}

// TestStoreIndexOtherChain finishes a handoff that was not given a block, for which
// the store has one of another chain from an earlier handoff.
func TestStoreIndexOtherChain(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	dir := t.TempDir()
	db, err := database.Create("ffldb", filepath.Join(dir, "db"), params.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	block := func(height int32, nonce uint32) *btcutil.Block {
		msg := wire.NewMsgBlock(&wire.BlockHeader{Nonce: nonce})
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: nonce}, nil, nil))
		tx.AddTxOut(wire.NewTxOut(1, []byte{txscript.OP_TRUE}))
		require.NoError(t, msg.AddTransaction(tx))
		b := btcutil.NewBlock(msg)
		b.SetHeight(height)

		return b
	}
	old, ours := block(2, 20), block(2, 21)
	one, three := block(1, 10), block(3, 30)
	finish := func(crash bool, blocks ...*btcutil.Block) int32 {
		index := NewStoreIndex(
			filepath.Join(dir, "idx"), db, params, true, nil,
		)
		require.NoError(t, index.PrepareHandoff(nil))
		for _, b := range blocks {
			_, _, err := index.HandoffBlock(b, nil)
			require.NoError(t, err)
		}
		if crash {
			require.NoError(t, index.SyncHandoff())
			require.NoError(t, index.Close())
			return 0
		}
		last, err := index.FinishHandoff(nil, []chainhash.Hash{
			*params.GenesisHash, *one.Hash(), *ours.Hash(),
			*three.Hash(),
		})
		require.NoError(t, err)

		return last
	}

	// Without the block, the index stops before it.
	require.EqualValues(t, 1, finish(false, one, three))
	require.NoError(t, DropStoreIndex(filepath.Join(dir, "idx")))

	// With the other one, it is built again.
	finish(true, one, old)
	require.EqualValues(t, -1, finish(false, three))
	require.EqualValues(t, 3, finish(false, one, ours, three))
}

// TestStoreIndexOldVersion opens a store that another version made, which is deleted
// so that it can be built again.
func TestStoreIndexOldVersion(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	dir := filepath.Join(t.TempDir(), "idx")
	index := NewStoreIndex(dir, nil, params, true, nil)
	require.NoError(t, index.open(indexstore.DefaultOptions()))
	salt := *index.store.Salt()
	require.NoError(t, index.Close())

	// Make it the first version, which had other names for scripts.
	path := filepath.Join(dir, "MANIFEST")
	manifest, err := os.ReadFile(path)
	require.NoError(t, err)
	require.EqualValues(t, 2, manifest[7])
	manifest[7] = 1
	body := manifest[:len(manifest)-4]
	sum := crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli))
	require.NoError(t, os.WriteFile(
		path, binary.LittleEndian.AppendUint32(body, sum), 0o600,
	))
	_, err = indexstore.Open(dir, indexstore.DefaultOptions())
	require.ErrorIs(t, err, indexstore.ErrVersion)

	require.NoError(t, index.open(indexstore.DefaultOptions()))
	require.NotEqual(t, salt, *index.store.Salt())
	require.NoError(t, index.Close())
}
