// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain/deltasync"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// writeBitcoind writes blocks to three files like those of bitcoind, of which it
// is still writing the last one. It returns the directory.
func writeBitcoind(t *testing.T, blocks []*wire.MsgBlock, key []byte) string {
	var files [3]bytes.Buffer
	for i, block := range blocks {
		f := &files[i*2/len(blocks)]
		for _, v := range []uint32{
			uint32(wire.TestNet), uint32(block.SerializeSize()),
		} {
			require.NoError(t, binary.Write(f, binary.LittleEndian, v))
		}
		require.NoError(t, block.Serialize(f))
	}
	files[1].Write(make([]byte, 1000))
	files[2].WriteString("half a block")

	dir := t.TempDir()
	for i := range files {
		raw := files[i].Bytes()
		for j := range raw {
			if key != nil {
				raw[j] ^= key[j%len(key)]
			}
		}
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, fmt.Sprintf("blk%05d.dat", i)), raw,
			0o600,
		))
	}
	if key != nil {
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "xor.dat"), key, 0o600,
		))
	}

	return dir
}

// TestBitcoind syncs from the files of a bitcoind, in which the blocks are in no
// useful order, and next to the genesis block and a stale one.
func TestBitcoind(t *testing.T) {
	require.Equal(t, wire.TestNet, chaincfg.RegressionNetParams.Net)

	chain := testChain(t)
	blocks := append([]*wire.MsgBlock{
		chaincfg.RegressionNetParams.GenesisBlock,
	}, chain...)
	stale := *chain[50]
	stale.Header.Nonce++
	for stale.Header.BlockHash()[31]&0x80 != 0 {
		stale.Header.Nonce++
	}
	blocks = append(blocks, &stale)
	rand.Shuffle(len(blocks), func(i, j int) {
		blocks[i], blocks[j] = blocks[j], blocks[i]
	})

	for _, key := range [][]byte{nil, {1, 2, 3, 4, 5, 6, 7, 8}} {
		dir := writeBitcoind(t, blocks, key)
		opts := &Config{
			Params: &chaincfg.RegressionNetParams, Bitcoind: dir,
			Dir: t.TempDir(), Workers: 2, Stop: int32(len(chain)),
		}
		require.NoError(t, run(t.Context(), opts))

		// The disk is too full at first.
		opts.MinFree = math.MaxUint64
		err := run(t.Context(), opts)
		require.ErrorIs(t, err, ErrDiskSpace)
		require.True(t, Resumable(err))
		opts.MinFree = 1
		require.NoError(t, run(t.Context(), opts))

		// Another network has nothing there.
		opts.Params, opts.Dir = &chaincfg.SimNetParams, t.TempDir()
		require.ErrorIs(t, run(t.Context(), opts), deltasync.ErrCorrupt)
	}

	// A changed transaction is found by the checks, and a changed header
	// leaves the later blocks without a parent.
	const record, header = 8, 80
	for _, offset := range []int{record + 40, record + header + 10} {
		dir := writeBitcoind(t, chain, nil)
		path := filepath.Join(dir, "blk00000.dat")
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		raw[offset] ^= 1
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		require.Error(t, run(t.Context(), &Config{
			Params: &chaincfg.RegressionNetParams, Bitcoind: dir,
			Dir: t.TempDir(), Workers: 2, Stop: int32(len(chain)),
		}))
	}

	// The files are only read.
	b, err := deltasync.OpenBitcoindBlocks(
		writeBitcoind(t, blocks, nil), wire.TestNet,
	)
	require.NoError(t, err)
	require.Equal(t, len(blocks), b.Len())
	require.ErrorIs(t, b.Put(1, nil), deltasync.ErrReadOnly)
	_, err = deltasync.OpenBitcoindBlocks(t.TempDir(), wire.TestNet)
	require.Error(t, err)
	require.False(t, errors.Is(err, deltasync.ErrCorrupt))
}
