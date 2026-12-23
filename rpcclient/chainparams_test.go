package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestNewChainParams makes sure the name of each of the default networks is
// mapped to the correct chain parameters when creating a new client.
func TestNewChainParams(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		params *chaincfg.Params
	}{{
		// The main network is the default.
		name:   "",
		params: &chaincfg.MainNetParams,
	}, {
		name:   chaincfg.MainNetParams.Name,
		params: &chaincfg.MainNetParams,
	}, {
		name:   chaincfg.TestNet3Params.Name,
		params: &chaincfg.TestNet3Params,
	}, {
		name:   chaincfg.TestNet4Params.Name,
		params: &chaincfg.TestNet4Params,
	}, {
		name:   chaincfg.TestNet5Params.Name,
		params: &chaincfg.TestNet5Params,
	}, {
		name:   chaincfg.RegressionNetParams.Name,
		params: &chaincfg.RegressionNetParams,
	}, {
		name:   chaincfg.SigNetParams.Name,
		params: &chaincfg.SigNetParams,
	}, {
		name:   chaincfg.SimNetParams.Name,
		params: &chaincfg.SimNetParams,
	}, {
		name: "testnet6",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// A client in HTTP POST mode doesn't connect to the
			// server until the first request is sent.
			client, err := New(&ConnConfig{
				Host:         "localhost:8332",
				User:         "user",
				Pass:         "pass",
				Params:       tc.name,
				HTTPPostMode: true,
				DisableTLS:   true,
			}, nil)
			if tc.params == nil {
				require.ErrorContains(t, err, "Unknown chain")

				return
			}
			require.NoError(t, err)
			defer client.Shutdown()

			require.Same(t, tc.params, client.chainParams)
		})
	}
}
