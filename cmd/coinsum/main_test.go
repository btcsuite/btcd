// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/blockchain/deltasync"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestRun compares both lines with sums that are made from the blocks. Every block
// has an output of each kind.
func TestRun(t *testing.T) {
	for _, coinStore := range []bool{false, true} {
		t.Run(fmt.Sprint(coinStore), func(t *testing.T) {
			testRun(t, coinStore)
		})
	}
}

func testRun(t *testing.T, coinStore bool) {
	params := chaincfg.RegressionNetParams
	dir := t.TempDir()
	db, err := database.Create(
		"ffldb", filepath.Join(dir, databaseDir), params.Net,
	)
	require.NoError(t, err)
	cfg := &blockchain.Config{
		DB: db, ChainParams: &params,
		TimeSource: blockchain.NewMedianTime(),
	}
	name := "database"
	if coinStore {
		cfg.CoinDir, name = filepath.Join(dir, coinStoreDir), "coin store"
	}
	chain, err := blockchain.New(cfg)
	require.NoError(t, err)

	scripts := []struct {
		script      []byte
		btcd, other bool
	}{
		{[]byte{txscript.OP_TRUE}, true, true},
		{nil, true, true},
		{[]byte{txscript.OP_RETURN}, false, false},
		{[]byte{txscript.OP_RETURN, txscript.OP_DATA_5}, false, false},
		{[]byte{txscript.OP_DATA_5, 1}, false, true},
		{[]byte{txscript.OP_PUSHDATA1}, false, true},
		{bytes.Repeat([]byte{txscript.OP_DATA_75}, 10_001), false, false},
	}
	const height = 12
	var (
		saved, all     deltasync.Summary
		savedMu, allMu = deltasync.NewMuHash(), deltasync.NewMuHash()
		prev           = params.GenesisBlock.Header
		hash           = *params.GenesisHash
	)
	for h := int32(1); h <= height; h++ {
		tx := wire.NewMsgTx(1)
		sig, err := txscript.NewScriptBuilder().AddInt64(int64(h)).
			AddInt64(0).Script()
		require.NoError(t, err)
		tx.AddTxIn(wire.NewTxIn(
			&wire.OutPoint{Index: wire.MaxPrevOutIndex}, sig, nil,
		))
		for i, s := range scripts {
			tx.AddTxOut(wire.NewTxOut(int64(h)*100+int64(i), s.script))
		}
		block := wire.NewMsgBlock(&wire.BlockHeader{
			Version: 4, PrevBlock: hash, MerkleRoot: tx.TxHash(),
			Timestamp: prev.Timestamp.Add(time.Minute),
			Bits:      params.PowLimitBits,
		})
		require.NoError(t, block.AddTransaction(tx))
		for {
			hash = block.BlockHash()
			target := blockchain.CompactToBig(block.Header.Bits)
			if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
				break
			}
			block.Header.Nonce++
		}
		_, _, err = chain.ProcessBlock(
			btcutil.NewBlock(block), blockchain.BFNone,
		)
		require.NoError(t, err)
		prev = block.Header

		for i, s := range scripts {
			op := wire.OutPoint{Hash: tx.TxHash(), Index: uint32(i)}
			coin := &coindelta.Coin{
				Value: tx.TxOut[i].Value, Height: h, CoinBase: true,
				PkScript: s.script,
			}
			if s.btcd {
				saved.Coins++
				saved.Amount += coin.Value
				savedMu.Add(op, coin)
			}
			if s.other {
				all.Coins++
				all.Amount += coin.Value
				allMu.Add(op, coin)
			}
		}
	}
	require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
	require.NoError(t, chain.Close())
	require.NoError(t, db.Close())

	line := func(name string, sum deltasync.Summary) string {
		return fmt.Sprintf("%s: height %d, block %v, txouts %d, "+
			"total_amount 0.%08d, muhash %v\n", name, height, hash,
			sum.Coins, sum.Amount, sum.MuHash)
	}
	saved.MuHash, all.MuHash = savedMu.Sum(), allMu.Sum()
	first := line(name, saved)
	second := line(name+", as Bitcoin Core counts", all)

	var out bytes.Buffer
	require.NoError(t, run(&out, dir, 3, true))
	require.True(t, bytes.HasPrefix(out.Bytes(), []byte(first+second)),
		out.String())
	out.Reset()
	require.NoError(t, run(&out, dir, 1, false))
	require.True(t, bytes.HasPrefix(out.Bytes(), []byte(first)), out.String())
	require.NotContains(t, out.String(), "Bitcoin Core")
}
