// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"fmt"
	"math/rand/v2"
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

// TestAddrNames compares the short way to the addresses of a script with the general
// one.
func TestAddrNames(t *testing.T) {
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
		var want, got []string
		_, addrs, _, err := txscript.ExtractPkScriptAddrs(script, params)
		if err == nil {
			for _, addr := range addrs {
				kind, data := addrName(addr)
				if data != nil {
					want = append(want, string(kind)+string(data))
				}
			}
		}
		addrNames(script, params, func(name []byte) {
			got = append(got, string(rune(name[0]))+string(name[1:]))
		})
		require.Equal(t, want, got, "script %x", script)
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
