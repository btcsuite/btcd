// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/netsync/fastsync"
	"github.com/stretchr/testify/require"
)

// TestWarmupServer checks the answers to RPC requests during the sync.
func TestWarmupServer(t *testing.T) {
	old := cfg
	defer func() { cfg = old }()
	cfg = &config{
		RPCUser: "admin", RPCPass: "a",
		RPCLimitUser: "guest", RPCLimitPass: "g",
	}

	s := new(warmupServer)
	s.auth.setAuth()
	call := func(user, pass, path, body string) (int, string) {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		if user != "" {
			r.SetBasicAuth(user, pass)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)

		return w.Code, w.Body.String()
	}
	const count = `{"jsonrpc":"1.0","id":7,"method":"getblockcount"}`
	const stop = `{"jsonrpc":"1.0","id":8,"method":"stop"}`

	for _, user := range []string{"", "admin", "guest"} {
		code, _ := call(user, "wrong", "/", stop)
		require.Equal(t, http.StatusUnauthorized, code)
	}
	code, _ := call("admin", "a", "/", "{")
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = call("admin", "a", "/ws", "")
	require.Equal(t, http.StatusServiceUnavailable, code)

	type reply struct {
		Result any
		Error  *btcjson.RPCError
		ID     int
	}
	one := func(user, pass, body string) (r reply) {
		code, text := call(user, pass, "/", body)
		require.Equal(t, http.StatusOK, code)
		require.NoError(t, json.Unmarshal([]byte(text), &r), text)

		return r
	}
	r := one("guest", "g", count)
	require.Equal(t, 7, r.ID)
	require.Nil(t, r.Result)
	require.Equal(t, btcjson.ErrRPCInWarmup, r.Error.Code)
	require.Contains(t, r.Error.Message, "headers")

	s.progress.Store(&fastsync.Progress{
		Headers: 1144, Tip: 1000, Blocks: 500, Checked: 400,
	})
	r = one("admin", "a", count)
	require.Contains(t, r.Error.Message, "500 of 1000 blocks")

	s.synced.Store(true)
	r = one("admin", "a", count)
	require.Equal(t, btcjson.ErrRPCInWarmup, r.Error.Code)
	require.Contains(t, r.Error.Message, "indexes")

	// Only the administrator may stop btcd.
	r = one("guest", "g", stop)
	require.Equal(t, btcjson.ErrRPCInWarmup, r.Error.Code)
	select {
	case <-shutdownRequestChannel:
		t.Fatal("stopped by the limited user")
	case <-time.After(50 * time.Millisecond):
	}
	code, text := call("admin", "a", "/", "["+count+","+stop+",1]")
	require.Equal(t, http.StatusOK, code)
	var replies []reply
	require.NoError(t, json.Unmarshal([]byte(text), &replies), text)
	require.Len(t, replies, 3)
	require.Equal(t, btcjson.ErrRPCInWarmup, replies[0].Error.Code)
	require.Equal(t, "btcd stopping.", replies[1].Result)
	require.Equal(t, btcjson.ErrRPCParse.Code, replies[2].Error.Code)
	select {
	case <-shutdownRequestChannel:
	case <-time.After(5 * time.Second):
		t.Fatal("not stopped")
	}
}

// TestNoFastSync checks when an empty database is synced block by block.
func TestNoFastSync(t *testing.T) {
	oldCfg, oldNet := cfg, activeNetParams
	defer func() { cfg, activeNetParams = oldCfg, oldNet }()

	tests := []struct {
		name   string
		net    *params
		cfg    config
		memory uint64
		reason string
		goos   string
	}{
		{"mainnet", &mainNetParams, config{}, 6e9, "", ""},
		{"small", &mainNetParams, config{}, 4 << 30, "memory", ""},
		{"small testnet4", &testNet4Params, config{TestNet4: true},
			4 << 30, "", ""},
		{"testnet4", &testNet4Params, config{TestNet4: true}, 0, "", ""},
		{"windows", &mainNetParams, config{}, 0, "Windows", "windows"},
		{"off", &mainNetParams, config{NoFastSync: true}, 0, "--nofastsync", ""},
		{"prune", &mainNetParams, config{Prune: 1536}, 0, "", ""},
		{"simnet", &simNetParams, config{
			SimNet: true, ConnectPeers: []string{"a"},
		}, 0, "private", ""},
		{"regtest", &regressionNetParams, config{
			RegressionTest: true, AddPeers: []string{"a"},
		}, 0, "private", ""},
		{"no seeds", &mainNetParams, config{
			DisableDNSSeed: true,
		}, 0, "no peers", ""},
		{"connect", &mainNetParams, config{
			DisableDNSSeed: true, ConnectPeers: []string{"a"},
		}, 0, "", ""},
		{"addpeer", &mainNetParams, config{
			DisableDNSSeed: true, AddPeers: []string{"a"},
		}, 0, "", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg, activeNetParams = &test.cfg, test.net
			reason := noFastSync(
				cmp.Or(test.goos, "linux"), test.memory,
			)
			if test.reason == "" {
				require.Empty(t, reason)
				return
			}
			require.Contains(t, reason, test.reason)
		})
	}
}
