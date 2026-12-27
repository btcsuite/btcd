// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btclog"
	"github.com/stretchr/testify/require"
)

// TestBadBlocks checks what the log says about a bad block.
func TestBadBlocks(t *testing.T) {
	var out bytes.Buffer
	old := log
	defer UseLogger(old)
	UseLogger(btclog.NewBackend(&out).Logger("SYNC"))

	remote, err := peer.NewOutboundPeer(&peer.Config{
		ChainParams: &chaincfg.MainNetParams,
	}, "192.0.2.1:8333")
	require.NoError(t, err)
	good, err := btcutil.NewBlock(chaincfg.MainNetParams.GenesisBlock).Bytes()
	require.NoError(t, err)
	task := func(raw []byte) checkTask {
		raw = slices.Clone(raw)
		block, err := btcutil.NewBlockFromBytes(raw)
		require.NoError(t, err)

		return checkTask{
			height: 7, block: block, origin: newOrigin(3, remote, raw),
		}
	}
	wrong := slices.Clone(good)
	wrong[130] ^= 0x10
	wrong[140] ^= 0x01

	// A block without a bad one before it is not worth a line.
	b := badBlocks{dir: t.TempDir(), check: func(height int32,
		block *btcutil.Block) error {

		require.EqualValues(t, 7, block.Height())
		root := blockchain.CalcMerkleRoot(block.Transactions(), false)
		if root != block.MsgBlock().Header.MerkleRoot {
			return errors.New("wrong root")
		}

		return nil
	}}
	b.passed(task(good))
	require.Empty(t, out.String())

	// The peer is to blame.
	b.failed(task(wrong), errors.New("no good"))
	require.Contains(t, out.String(), "at height 7 from peer 3, 192.0.2.1:8333")
	require.Contains(t, out.String(), "no good")
	require.Contains(t, out.String(), "the ones that the peer sent")
	b.passed(task(good))
	require.Contains(t, out.String(), "2 of them changed, at offsets 130 to 140")
	require.Empty(t, b.blocks)
	files, err := filepath.Glob(filepath.Join(b.dir, "badblock-7-*.raw"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	saved, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.Equal(t, wrong, saved)

	// This machine is.
	out.Reset()
	damaged := task(good)
	raw, err := damaged.block.Bytes()
	require.NoError(t, err)
	raw[130]++
	b.failed(damaged, errors.New("no good"))
	require.Contains(t, out.String(), "changed in memory")
	require.NotContains(t, out.String(), "the peer sent")

	// The bytes are right, but the check has failed.
	out.Reset()
	b.failed(task(good), errors.New("no good"))
	require.Contains(t, out.String(), "valid when they are checked again")
	require.NotContains(t, out.String(), "the ones that the peer sent")
	b.passed(task(good))
	require.Contains(t, out.String(), "the same bytes")

	// Many bad blocks fill neither the memory nor the disk.
	b.check = func(int32, *btcutil.Block) error { return errors.New("no") }
	for height := range int32(100) {
		bad := task(wrong)
		bad.height = height
		b.failed(bad, errors.New("no good"))
	}
	require.Len(t, b.blocks, maxBadBlocks)
	files, err = filepath.Glob(filepath.Join(b.dir, "*"))
	require.NoError(t, err)
	require.LessOrEqual(t, len(files), maxBadBlocks)
}

// TestDifference checks how two versions of a block are compared.
func TestDifference(t *testing.T) {
	good := bytes.Repeat([]byte{1}, 100)
	bad := slices.Clone(good)
	bad[10], bad[90] = 2, 3
	require.Contains(t, difference(bad, good), "100 bytes, 2 of them "+
		"changed, at offsets 10 to 90, which start with 0201")
	bad = append(slices.Clone(good), 5)
	require.Equal(t, "101 bytes instead of 100, and the same up to the end "+
		"of the shorter one", difference(bad, good))
	bad = append(slices.Clone(good[:98]), 7)
	require.Contains(t, difference(bad, good), "99 bytes instead of 100, 1 "+
		"of them changed, at offsets 98 to 98, which start with 07 "+
		"instead of 01")
}
