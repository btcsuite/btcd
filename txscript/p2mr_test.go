// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"testing"
	"testing/quick"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestPayToMerkleRootScriptInvalid checks that PayToMerkleRootScript only
// accepts a 32-byte Merkle root.
func TestPayToMerkleRootScriptInvalid(t *testing.T) {
	t.Parallel()

	for _, size := range []int{0, 1, 20, 31, 33, 64} {
		script, err := PayToMerkleRootScript(make([]byte, size))
		require.Nil(t, script)
		require.True(t, IsErrorCode(err, ErrInvalidMerkleRootLen),
			"size %d: %v", size, err)
	}
}

// TestP2MRScriptRoundTrip checks, for random Merkle roots, that every way of
// building and reading a P2MR output script agrees: the script builder, the
// address, script classification and address extraction, and PkScript.
func TestP2MRScriptRoundTrip(t *testing.T) {
	t.Parallel()

	roundTrip := func(merkleRoot [32]byte) bool {
		script, err := PayToMerkleRootScript(merkleRoot[:])
		if err != nil {
			t.Logf("PayToMerkleRootScript: %v", err)
			return false
		}

		want := append([]byte{OP_2, OP_DATA_32}, merkleRoot[:]...)
		if !bytes.Equal(script, want) {
			t.Logf("script %x, want %x", script, want)
			return false
		}

		if !IsPayToMerkleRoot(script) || !IsWitnessProgram(script) ||
			IsPayToTaproot(script) ||
			GetScriptClass(script) != WitnessV2P2MRTy {

			t.Logf("script %x misclassified as %v", script,
				GetScriptClass(script))
			return false
		}

		version, program, err := ExtractWitnessProgramInfo(script)
		if err != nil || version != P2MRWitnessVersion ||
			!bytes.Equal(program, merkleRoot[:]) {

			t.Logf("witness program info: %v %x %v", version,
				program, err)
			return false
		}

		for _, net := range []*chaincfg.Params{
			&chaincfg.MainNetParams, &chaincfg.TestNet3Params,
			&chaincfg.RegressionNetParams, &chaincfg.SimNetParams,
		} {
			addr, err := address.NewAddressP2MR(merkleRoot[:], net)
			if err != nil {
				t.Logf("NewAddressP2MR: %v", err)
				return false
			}

			addrScript, err := PayToAddrScript(addr)
			if err != nil || !bytes.Equal(addrScript, script) {
				t.Logf("PayToAddrScript: %x %v", addrScript, err)
				return false
			}

			class, addrs, reqSigs, err := ExtractPkScriptAddrs(
				script, net,
			)
			if err != nil || class != WitnessV2P2MRTy ||
				reqSigs != 1 || len(addrs) != 1 ||
				addrs[0].EncodeAddress() != addr.EncodeAddress() {

				t.Logf("ExtractPkScriptAddrs: %v %v %v %v",
					class, addrs, reqSigs, err)
				return false
			}
		}

		pkScript, err := ParsePkScript(script)
		if err != nil || pkScript.Class() != WitnessV2P2MRTy ||
			!bytes.Equal(pkScript.Script(), script) {

			t.Logf("ParsePkScript: %v %v", pkScript, err)
			return false
		}

		return true
	}

	require.NoError(t, quick.Check(roundTrip, nil))
}

// TestP2MRScriptNotSpendableByKey checks that a P2MR output script is not
// classified as any of the key-spendable output types, whatever its Merkle
// root. Unlike P2TR, a P2MR output has no key path.
func TestP2MRScriptNotSpendableByKey(t *testing.T) {
	t.Parallel()

	// Use a Merkle root that is a valid x-only public key, so that the
	// same 32 bytes after OP_1 would be a valid P2TR output.
	key := hexToBytes("d6889cb081036e0faefa3a35157ad71086b123b2b144b6" +
		"49798b494c300a961d")

	p2mr, err := PayToMerkleRootScript(key)
	require.NoError(t, err)
	require.Equal(t, WitnessV2P2MRTy, GetScriptClass(p2mr))
	require.False(t, IsPayToTaproot(p2mr))

	p2tr := append([]byte{OP_1, OP_DATA_32}, key...)
	require.Equal(t, WitnessV1TaprootTy, GetScriptClass(p2tr))
	require.False(t, IsPayToMerkleRoot(p2tr))
}
