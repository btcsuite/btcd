package main

import "testing"

// TestNetParamsRPCPort ensures each network's default RPC port is the one
// btcctl (without --wallet) and btcwallet connect to.  btcwallet serves its
// own RPC server on a different port, which btcd must not take by default.
func TestNetParamsRPCPort(t *testing.T) {
	tests := []struct {
		params *params
		want   string
	}{
		{&mainNetParams, "8334"},
		{&regressionNetParams, "18334"},
		{&testNet3Params, "18334"},
		{&testNet4Params, "48334"},
		{&simNetParams, "18556"},
		{&sigNetParams, "38334"},
	}

	for _, test := range tests {
		if test.params.rpcPort != test.want {
			t.Errorf("%s: got RPC port %s, want %s",
				test.params.Name, test.params.rpcPort,
				test.want)
		}
	}
}
