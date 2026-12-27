// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// requireScripts compares scanBlockScripts with a decoded block.
func requireScripts(t require.TestingT, block *wire.MsgBlock, raw []byte) {
	var (
		want   [][]byte
		inputs int
	)
	for i, tx := range block.Transactions {
		for _, out := range tx.TxOut {
			want = append(want, out.PkScript)
		}
		if i > 0 {
			inputs += len(tx.TxIn)
		}
	}
	scripts, n, err := scanBlockScripts(raw)
	require.NoError(t, err)
	require.Equal(t, inputs, n)
	require.Len(t, scripts, len(want))
	for i := range want {
		require.True(t, bytes.Equal(want[i], scripts[i]))
	}
}

// TestScanBlockScripts compares the scan with the decoder for a full mainnet block
// and for random ones, and checks that it fails for every shorter input.
func TestScanBlockScripts(t *testing.T) {
	t.Parallel()

	real := loadEraBlock(t, 866342, 1729333777, eraFlags).block
	raw, err := real.Bytes()
	require.NoError(t, err)
	requireScripts(t, real.MsgBlock(), raw)

	rng := rand.New(rand.NewPCG(5, 6))
	random := func(limit int) []byte {
		b := make([]byte, rng.IntN(limit))
		for i := range b {
			b[i] = byte(rng.Uint32())
		}

		return b
	}
	for range 100 {
		block := wire.NewMsgBlock(&wire.BlockHeader{})
		for range 1 + rng.IntN(5) {
			tx := wire.NewMsgTx(2)
			segwit := rng.IntN(2) == 0
			for range 1 + rng.IntN(4) {
				in := wire.NewTxIn(
					&wire.OutPoint{Hash: chainhash.Hash{1}},
					random(600), nil,
				)
				for range rng.IntN(4) {
					if segwit {
						in.Witness = append(
							in.Witness, random(300),
						)
					}
				}
				tx.AddTxIn(in)
			}
			for range rng.IntN(5) {
				tx.AddTxOut(wire.NewTxOut(5, random(600)))
			}
			require.NoError(t, block.AddTransaction(tx))
		}
		var buf bytes.Buffer
		require.NoError(t, block.Serialize(&buf))
		requireScripts(t, block, buf.Bytes())

		// The database may have more bytes after a block.
		requireScripts(t, block, append(buf.Bytes(), 1, 2, 3))
		for n := range buf.Len() {
			_, _, err := scanBlockScripts(buf.Bytes()[:n])
			require.Error(t, err)
		}
	}
}

// TestDecodeSpentScripts compares the scripts with those of the full decoder.
func TestDecodeSpentScripts(t *testing.T) {
	t.Parallel()

	stxos := []SpentTxOut{
		{Amount: 1, Height: 5, PkScript: []byte{0x51}},
		{Amount: 2, Height: 6, IsCoinBase: true, PkScript: []byte{}},
		{Amount: 3, Height: 0, PkScript: bytes.Repeat([]byte{7}, 300)},
	}
	raw := serializeSpendJournalEntry(stxos)
	scripts, err := decodeSpentScripts(raw, len(stxos))
	require.NoError(t, err)
	for i := range stxos {
		require.True(t, bytes.Equal(stxos[i].PkScript, scripts[i]))
	}

	scripts, err = decodeSpentScripts(nil, 0)
	require.NoError(t, err)
	require.Empty(t, scripts)

	// The entry of a pruned block is gone.
	_, err = decodeSpentScripts(nil, 1)
	require.Error(t, err)
	_, err = decodeSpentScripts(raw, len(stxos)+1)
	require.Error(t, err)
}

// FuzzScanBlockScripts checks that the scan agrees with the decoder on all blocks
// that this accepts.
func FuzzScanBlockScripts(f *testing.F) {
	raw, err := loadEraBlock(f, 866342, 1729333777, eraFlags).block.Bytes()
	require.NoError(f, err)
	f.Add(raw[:200])
	f.Fuzz(func(t *testing.T, raw []byte) {
		var block wire.MsgBlock
		if block.Deserialize(bytes.NewReader(raw)) != nil {
			_, _, _ = scanBlockScripts(raw)
			return
		}
		requireScripts(t, &block, raw)
	})
}
