// Copyright (c) 2026 The btcsuite developers.
// Use of this source code is governed by an ISC license in the LICENSE file.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// TestInvalidOrphanDoesNotStrandSiblings checks that an invalid orphan cannot
// prevent a valid sibling and its child from connecting after their parent.
func TestInvalidOrphanDoesNotStrandSiblings(t *testing.T) {
	params := chaincfg.RegressionNetParams
	chain, tearDown, err := chainSetup(t.Name(), &params)
	require.NoError(t, err)
	t.Cleanup(tearDown)

	ts := txscript.Bip16Activation.Unix() + 600
	parent := mineReorgOrderBlock(
		t, *params.GenesisHash, 1, ts, 1, nil, 0, &params,
	)
	bad := mineReorgOrderBlock(
		t, *parent.Hash(), 2, ts, 2, nil, 0, &params,
	)
	good := mineReorgOrderBlock(
		t, *parent.Hash(), 2, ts+10, 3, nil, 0, &params,
	)
	grandchild := mineReorgOrderBlock(
		t, *good.Hash(), 3, ts+20, 4, nil, 0, &params,
	)

	for _, orphanBlock := range []*btcutil.Block{bad, good, grandchild} {
		isMain, isOrphan, err := chain.ProcessBlock(orphanBlock, BFNone)
		require.NoError(t, err)
		require.False(t, isMain)
		require.True(t, isOrphan)
	}

	// The parent connects, but ProcessBlock still reports the bad child's
	// contextual timestamp error to preserve its existing error contract.
	_, _, err = chain.ProcessBlock(parent, BFNone)
	var ruleErr RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, ErrTimeTooOld, ruleErr.ErrorCode)

	best := chain.BestSnapshot()
	require.Equal(t, int32(3), best.Height)
	require.Equal(t, *grandchild.Hash(), best.Hash)
	require.False(t, chain.IsKnownOrphan(good.Hash()))
	require.False(t, chain.IsKnownOrphan(grandchild.Hash()))
}
