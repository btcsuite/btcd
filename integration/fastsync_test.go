// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// This file is ignored during the regular tests due to the following build tag.
//go:build rpctest
// +build rpctest

package integration

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestFastSync runs btcd with an empty database. It has to say that it is syncing,
// stop, go on, and follow the chain like any other node afterwards.
func TestFastSync(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"archive": nil, "prune": {"--prune=1536"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testFastSync(t, args)
		})
	}
}

// TestFastSyncCatchUp stops a synced btcd, lets the chain get far ahead with
// transactions that spend old and new coins, and starts it again.
func TestFastSyncCatchUp(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"archive": nil, "prune": {"--prune=1536"},
		"txindex": {"--txindex"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testFastSyncCatchUp(t, args)
		})
	}
}

func testFastSyncCatchUp(t *testing.T, extra []string) {
	const behind = 400
	miner, err := rpctest.New(&chaincfg.SimNetParams, nil, nil, "")
	require.NoError(t, err)
	require.NoError(t, miner.SetUp(true, 60))
	t.Cleanup(func() { _ = miner.TearDown() })
	_, err = miner.Client.Generate(300)
	require.NoError(t, err)

	// spend pays to a few scripts that nobody spends from, with coins of the
	// wallet of the miner.
	var made []*chainhash.Hash
	spend := func(blocks int) {
		t.Helper()
		for i := range blocks {
			if i%20 == 0 {
				hash, err := miner.SendOutputs([]*wire.TxOut{
					wire.NewTxOut(1e8, []byte{0x51}),
					wire.NewTxOut(2e8, []byte{0x52}),
				}, 10)
				require.NoError(t, err)
				made = append(made, hash)
			}
			_, err := miner.Client.Generate(1)
			require.NoError(t, err)
		}
	}
	spend(100)

	dir := t.TempDir()
	exe := filepath.Join(dir, "btcd")
	out, err := exec.Command(
		"go", "build", "-ldflags=-X main.fastSyncSimNet=1", "-o", exe,
		"github.com/btcsuite/btcd",
	).CombinedOutput()
	require.NoError(t, err, string(out))

	listen, rpcListen := rpctest.ListenAddressGenerator()
	start := func() *exec.Cmd {
		cmd := exec.Command(exe, append([]string{
			"--simnet", "--configfile=" + filepath.Join(dir, "none"),
			"--datadir=" + filepath.Join(dir, "data"),
			"--logdir=" + filepath.Join(dir, "logs"),
			"--listen=" + listen, "--rpclisten=" + rpcListen,
			"--rpcuser=admin", "--rpcpass=secret", "--notls",
			"--connect=" + miner.P2PAddress(),
		}, extra...)...)
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })

		return cmd
	}
	admin, err := rpcclient.New(&rpcclient.ConnConfig{
		Host: rpcListen, User: "admin", Pass: "secret",
		DisableTLS: true, HTTPPostMode: true,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(admin.Shutdown)
	reaches := func() {
		t.Helper()
		_, want, err := miner.Client.GetBestBlock()
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			height, err := admin.GetBlockCount()
			return err == nil && height == int64(want)
		}, 2*time.Minute, 100*time.Millisecond)
	}
	stop := func(cmd *exec.Cmd) {
		t.Helper()
		_, err := admin.RawRequest("stop", nil)
		require.NoError(t, err)
		require.NoError(t, cmd.Wait())
	}
	cmd := start()
	reaches()
	stop(cmd)
	first := len(made)

	spend(behind)
	cmd = start()
	reaches()

	logs, err := filepath.Glob(filepath.Join(dir, "logs", "*", "btcd.log"))
	require.NoError(t, err)
	require.Len(t, logs, 1)
	text, err := os.ReadFile(logs[0])
	require.NoError(t, err)
	require.Contains(t, string(text), "catching up on")
	require.NotContains(t, string(text), "has failed")
	require.Equal(t, 2, strings.Count(string(text), "handed the chain"))

	// The outputs of the transactions, of which the wallet has spent some
	// again, are the same as those of the miner.
	require.Greater(t, len(made), first)
	for _, hash := range made {
		for i := range uint32(3) {
			theirs, err := miner.Client.GetTxOut(hash, i, false)
			require.NoError(t, err)
			ours, err := admin.GetTxOut(hash, i, false)
			require.NoError(t, err)
			require.Equal(t, theirs, ours, "%v:%d", hash, i)
		}
	}
	for _, height := range []int64{1, 500, 700} {
		hash, err := miner.Client.GetBlockHash(height)
		require.NoError(t, err)
		theirs, err := miner.Client.GetCFilterHeader(
			hash, wire.GCSFilterRegular,
		)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			ours, err := admin.GetCFilterHeader(
				hash, wire.GCSFilterRegular,
			)
			return err == nil && ours.PrevFilterHeader ==
				theirs.PrevFilterHeader &&
				slices.EqualFunc(ours.FilterHashes,
					theirs.FilterHashes,
					func(a, b *chainhash.Hash) bool {
						return *a == *b
					})
		}, time.Minute, 100*time.Millisecond, height)
	}

	// It goes on like any other node.
	spend(5)
	reaches()
	stop(cmd)
}

func testFastSync(t *testing.T, extra []string) {
	const numBlocks = 700
	miner, err := rpctest.New(&chaincfg.SimNetParams, nil, nil, "")
	require.NoError(t, err)
	require.NoError(t, miner.SetUp(false, 0))
	t.Cleanup(func() { _ = miner.TearDown() })
	_, err = miner.Client.Generate(numBlocks)
	require.NoError(t, err)

	dir := t.TempDir()
	exe := filepath.Join(dir, "btcd")
	out, err := exec.Command(
		"go", "build", "-ldflags=-X main.fastSyncSimNet=1", "-o", exe,
		"github.com/btcsuite/btcd",
	).CombinedOutput()
	require.NoError(t, err, string(out))

	data := filepath.Join(dir, "data")
	listen, rpcListen := rpctest.ListenAddressGenerator()
	start := func(args ...string) *exec.Cmd {
		cmd := exec.Command(exe, append([]string{
			"--simnet", "--configfile=" + filepath.Join(dir, "none"),
			"--datadir=" + data,
			"--logdir=" + filepath.Join(dir, "logs"),
			"--listen=" + listen, "--rpclisten=" + rpcListen,
			"--rpcuser=admin", "--rpcpass=secret",
			"--rpclimituser=guest", "--rpclimitpass=guest",
			"--notls",
		}, append(args, extra...)...)...)
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })

		return cmd
	}
	client := func(user, pass string) *rpcclient.Client {
		c, err := rpcclient.New(&rpcclient.ConnConfig{
			Host: rpcListen, User: user, Pass: pass,
			DisableTLS: true, HTTPPostMode: true,
		}, nil)
		require.NoError(t, err)
		t.Cleanup(c.Shutdown)

		return c
	}
	admin := client("admin", "secret")
	warmup := func(err error) bool {
		var rpcErr *btcjson.RPCError
		return errors.As(err, &rpcErr) &&
			rpcErr.Code == btcjson.ErrRPCInWarmup
	}

	// Nobody listens at this address, so the headers don't come.
	cmd := start("--connect=127.0.0.1:1")
	require.Eventually(t, func() bool {
		_, err := admin.GetBlockCount()
		return warmup(err) && strings.Contains(err.Error(), "headers")
	}, time.Minute, 100*time.Millisecond)
	_, err = client("admin", "wrong").GetBlockCount()
	require.Error(t, err)
	require.False(t, warmup(err))
	_, err = client("guest", "guest").RawRequest("stop", nil)
	require.True(t, warmup(err), err)

	// The administrator can stop it.
	_, err = admin.RawRequest("stop", nil)
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	require.DirExists(t, filepath.Join(data, "simnet", "fastsync"))

	// The other sync leaves the last blocks to the normal one.
	connect := "--connect=" + miner.P2PAddress()
	reaches := func(want int64) {
		t.Helper()
		require.Eventually(t, func() bool {
			height, err := admin.GetBlockCount()
			return err == nil && height == want
		}, 2*time.Minute, 100*time.Millisecond)
		ours, err := admin.GetBestBlockHash()
		require.NoError(t, err)
		theirs, err := miner.Client.GetBestBlockHash()
		require.NoError(t, err)
		require.Equal(t, theirs, ours)
	}
	cmd = start(connect)
	reaches(numBlocks)
	require.NoDirExists(t, filepath.Join(data, "simnet", "fastsync"))
	logs, err := filepath.Glob(filepath.Join(dir, "logs", "*", "btcd.log"))
	require.NoError(t, err)
	require.Len(t, logs, 1)
	text, err := os.ReadFile(logs[0])
	require.NoError(t, err)
	require.Contains(t, string(text), "handed the chain to btcd")

	// The filters came with the blocks.
	require.NotContains(t, string(text), "Catching up indexes")
	info, err := admin.GetBlockChainInfo()
	require.NoError(t, err)
	require.Equal(t, len(extra) > 0, info.Pruned)
	for _, height := range []int64{0, 1, 300, numBlocks} {
		hash, err := miner.Client.GetBlockHash(height)
		require.NoError(t, err)
		for _, get := range []func(*rpcclient.Client) (any, error){
			func(c *rpcclient.Client) (any, error) {
				return c.GetCFilter(hash, wire.GCSFilterRegular)
			},
			func(c *rpcclient.Client) (any, error) {
				return c.GetCFilterHeader(
					hash, wire.GCSFilterRegular,
				)
			},
		} {
			theirs, err := get(miner.Client)
			require.NoError(t, err)
			ours, err := get(admin)
			require.NoError(t, err)
			require.Equal(t, theirs, ours, height)
		}
	}

	_, err = miner.Client.Generate(3)
	require.NoError(t, err)
	reaches(numBlocks + 3)

	// A synced btcd starts like any other.
	_, err = admin.RawRequest("stop", nil)
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	_, err = miner.Client.Generate(3)
	require.NoError(t, err)
	cmd = start(connect)
	reaches(numBlocks + 6)
	_, err = admin.RawRequest("stop", nil)
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
}
