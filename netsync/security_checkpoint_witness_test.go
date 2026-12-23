// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package netsync

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestCheckpointFastAddRejectsAlteredWitness checks that a verified header
// checkpoint does not authorize different witness bytes for that block.
func TestCheckpointFastAddRejectsAlteredWitness(t *testing.T) {
	params := chaincfg.RegressionNetParams
	blocks := generateTestBlocks(t, &params, 2)
	params.Checkpoints = []chaincfg.Checkpoint{{
		Height: 2,
		Hash:   blocks[1].Hash(),
	}}

	msg := blocks[0].MsgBlock()
	msg.Transactions[0].TxIn[0].Witness = wire.TxWitness{{0x01}}
	altered := btcutil.NewBlock(msg)
	require.Equal(t, blocks[0].Hash(), altered.Hash())

	sm, tearDown := makeMockSyncManager(t, &params)
	defer tearDown()
	sm.ibdMode = true
	for _, block := range blocks {
		_, err := sm.chain.ProcessBlockHeader(
			&block.MsgBlock().Header, blockchain.BFNone, false,
		)
		require.NoError(t, err)
	}
	_, flags := sm.checkHeadersList(altered.Hash())
	require.Equal(t, blockchain.BFFastAdd, flags)
	_, _, err := sm.chain.ProcessBlock(altered, flags)
	var ruleErr blockchain.RuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, blockchain.ErrUnexpectedWitness, ruleErr.ErrorCode)
	require.Equal(t, int32(0), sm.chain.BestSnapshot().Height)
}
