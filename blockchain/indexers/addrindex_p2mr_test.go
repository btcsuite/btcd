// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// TestAddrToKeyP2MR checks that P2MR addresses are indexed under their own
// key type, and so never share a key with a taproot output that has the same
// 32-byte witness program.
func TestAddrToKeyP2MR(t *testing.T) {
	t.Parallel()

	// The Merkle root of BIP-360 vector p2mr_single_leaf_script_tree.
	program, err := hex.DecodeString("c525714a7f49c28aedbbba78c005931a" +
		"81c234b2f6c99a73e4d06082adc8bf2b")
	require.NoError(t, err)

	p2mr, err := address.NewAddressP2MR(program, &chaincfg.MainNetParams)
	require.NoError(t, err)
	p2tr, err := address.NewAddressTaproot(
		program, &chaincfg.MainNetParams,
	)
	require.NoError(t, err)

	p2mrKey, err := addrToKey(p2mr)
	require.NoError(t, err)
	require.Equal(t, byte(addrKeyTypeP2MR), p2mrKey[0])
	require.Equal(t, address.Hash160(program), p2mrKey[1:])

	p2trKey, err := addrToKey(p2tr)
	require.NoError(t, err)
	require.NotEqual(t, p2trKey, p2mrKey)

	// The key is the same whichever way the address is reached: built
	// directly, decoded from its string, or extracted from the output
	// script.
	decoded, err := address.DecodeAddress(
		p2mr.EncodeAddress(), &chaincfg.MainNetParams,
	)
	require.NoError(t, err)
	decodedKey, err := addrToKey(decoded)
	require.NoError(t, err)
	require.Equal(t, p2mrKey, decodedKey)

	pkScript, err := txscript.PayToMerkleRootScript(program)
	require.NoError(t, err)
	_, addrs, _, err := txscript.ExtractPkScriptAddrs(
		pkScript, &chaincfg.MainNetParams,
	)
	require.NoError(t, err)
	require.Len(t, addrs, 1)
	extractedKey, err := addrToKey(addrs[0])
	require.NoError(t, err)
	require.Equal(t, p2mrKey, extractedKey)
}
