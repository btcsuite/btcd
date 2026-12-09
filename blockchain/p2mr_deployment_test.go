// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestP2MRDeploymentState checks the BIP-360 P2MR deployment on every
// network: always active on regtest and simnet, and defined but never started
// on the public networks, since BIP-360 has no activation parameters yet.
func TestP2MRDeploymentState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		params *chaincfg.Params
		want   ThresholdState
	}{
		{&chaincfg.MainNetParams, ThresholdDefined},
		{&chaincfg.TestNet3Params, ThresholdDefined},
		{&chaincfg.TestNet4Params, ThresholdDefined},
		{&chaincfg.SigNetParams, ThresholdDefined},
		{&chaincfg.RegressionNetParams, ThresholdActive},
		{&chaincfg.SimNetParams, ThresholdActive},
	}

	for _, test := range tests {
		chain := newFakeChain(test.params)

		// At genesis, and after a block whose median time past is
		// now.
		tip := chain.bestChain.Tip()
		node := newFakeNode(
			tip, 4, test.params.PowLimitBits, time.Now(),
		)
		chain.index.AddNode(node)
		chain.bestChain.SetTip(node)

		for _, prev := range []*blockNode{tip, node} {
			state, err := chain.deploymentState(
				prev, chaincfg.DeploymentP2MR,
			)
			require.NoError(t, err, test.params.Name)
			require.Equal(t, test.want, state, test.params.Name)
		}

		active, err := chain.IsDeploymentActive(chaincfg.DeploymentP2MR)
		require.NoError(t, err)
		require.Equal(t, test.want == ThresholdActive, active,
			test.params.Name)
	}
}

// TestP2MRDeploymentBit checks that the P2MR deployment's version bit is not
// shared with another deployment on any network.
func TestP2MRDeploymentBit(t *testing.T) {
	t.Parallel()

	for _, params := range []*chaincfg.Params{
		&chaincfg.MainNetParams, &chaincfg.TestNet3Params,
		&chaincfg.TestNet4Params, &chaincfg.SigNetParams,
		&chaincfg.RegressionNetParams, &chaincfg.SimNetParams,
	} {
		bit := params.Deployments[chaincfg.DeploymentP2MR].BitNumber
		for id, d := range params.Deployments {
			if id == chaincfg.DeploymentP2MR {
				continue
			}
			require.NotEqual(t, bit, d.BitNumber, "%s: deployment %d",
				params.Name, id)
		}
	}
}
