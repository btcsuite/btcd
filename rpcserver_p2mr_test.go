// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestHandleDecodeScriptP2MR checks that decodescript reports a BIP-360 P2MR
// output script with its type and address.
func TestHandleDecodeScriptP2MR(t *testing.T) {
	t.Parallel()

	// The output script of BIP-360 vector p2mr_single_leaf_script_tree.
	const script = "5220c525714a7f49c28aedbbba78c005931a81c234b2f6c99a7" +
		"3e4d06082adc8bf2b"

	tests := []struct {
		params *chaincfg.Params
		addr   string
	}{{
		params: &chaincfg.MainNetParams,
		addr: "bc1zc5jhzjnlf8pg4mdmhfuvqpvnr2quyd9j7mye5uly6psg9twg" +
			"hu4ssr0v9k",
	}, {
		params: &chaincfg.RegressionNetParams,
		addr: "bcrt1zc5jhzjnlf8pg4mdmhfuvqpvnr2quyd9j7mye5uly6psg9t" +
			"wghu4s2jn92r",
	}}

	for _, test := range tests {
		s := &rpcServer{cfg: rpcserverConfig{ChainParams: test.params}}
		result, err := handleDecodeScript(
			s, btcjson.NewDecodeScriptCmd(script),
			make(chan struct{}),
		)
		require.NoError(t, err, test.params.Name)

		reply, ok := result.(btcjson.DecodeScriptResult)
		require.True(t, ok, "result is %T", result)
		require.Equal(t, "witness_v2_p2mr", reply.Type)
		require.Equal(t, []string{test.addr}, reply.Addresses)
		require.Equal(t, test.addr, reply.Address)
		require.Equal(t, int32(1), reply.ReqSigs)
		require.Equal(t, "2 c525714a7f49c28aedbbba78c005931a81c234b2f6c9"+
			"9a73e4d06082adc8bf2b", reply.Asm)
	}
}

// TestDeploymentForkName checks that getblockchaininfo has a name for every
// defined deployment, P2MR included: an unnamed one fails the whole call.
func TestDeploymentForkName(t *testing.T) {
	t.Parallel()

	seen := make(map[string]int)
	for id := 0; id < chaincfg.DefinedDeployments; id++ {
		name, ok := deploymentForkName(id)
		require.True(t, ok, "deployment %d", id)
		require.NotEmpty(t, name)

		prev, dup := seen[name]
		require.False(t, dup, "%q: deployments %d and %d", name, prev, id)
		seen[name] = id
	}

	name, ok := deploymentForkName(chaincfg.DeploymentP2MR)
	require.True(t, ok)
	require.Equal(t, "p2mr", name)

	_, ok = deploymentForkName(chaincfg.DefinedDeployments)
	require.False(t, ok)
}
