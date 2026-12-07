// Copyright (c) 2026 The btcd developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import "testing"

// TestSigNetRPCPort ensures btcd's signet RPC port follows the same
// convention as every other network: it is the wallet's well-known RPC port
// plus two, so btcd and btcwallet can run on the same host without binding
// the same port (see the mainNetParams comment). For signet the well-known
// port is 38332, so btcd must listen on 38334. This also matches btcctl's
// default when it talks to btcd directly on signet
// (cmd/btcctl/config.go, the non-wallet SigNetParams case).
func TestSigNetRPCPort(t *testing.T) {
	const walletPort = "38332"
	if sigNetParams.rpcPort == walletPort {
		t.Fatalf("signet btcd rpcPort %s collides with the wallet port; "+
			"it must be 38334 (wallet port + 2)", sigNetParams.rpcPort)
	}
	if got := sigNetParams.rpcPort; got != "38334" {
		t.Fatalf("signet btcd rpcPort = %s, want 38334", got)
	}
}
