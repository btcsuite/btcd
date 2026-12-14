// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package address_test

import (
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// p2mrVectorAddresses are the Merkle roots and mainnet addresses of every
// BIP-360 construction vector that has one (bitcoin/bips commit 0eb2775b,
// bip-0360/ref-impl/common/tests/data). The txscript package checks the same
// vectors from the JSON files; they are repeated here so the address module
// tests stand alone.
var p2mrVectorAddresses = []struct {
	name string
	root string
	addr string
}{
	{
		name: "p2mr_construction/p2mr_single_leaf_script_tree",
		root: "c525714a7f49c28aedbbba78c005931a81c234b2f6c99a73e4d06082adc8bf2b",
		addr: "bc1zc5jhzjnlf8pg4mdmhfuvqpvnr2quyd9j7mye5uly6psg9twghu4ssr0v9k",
	},
	{
		name: "p2mr_construction/p2mr_different_version_leaves",
		root: "6c2dc106ab816b73f9d07e3cd1ef2c8c1256f519748e0813e4edd2405d277bef",
		addr: "bc1zdskuzp4ts94h87ws0c7drmev3sf9dagewj8qsylyahfyqhf800hsam4d6e",
	},
	{
		name: "p2mr_construction/p2mr_simple_lightning_contract",
		root: "41646f8c1fe2a96ddad7f5471bc4fee7da98794ef8c45a4f4fc6a559d60c9f6b",
		addr: "bc1zg9jxlrqlu25kmkkh74r3h387uldfs72wlrz95n60c6j4n4svna4s4lhfhe",
	},
	{
		name: "p2mr_construction/p2mr_two_leaf_same_version",
		root: "ab179431c28d3b68fb798957faf5497d69c883c6fb1e1cd9f81483d87bac90cc",
		addr: "bc1z4vtegvwz35ak37me39tl4a2f045u3q7xlv0pek0czjpas7avjrxqz20g2y",
	},
	{
		name: "p2mr_construction/p2mr_three_leaf_complex",
		root: "ccbd66c6f7e8fdab47b3a486f59d28262be857f30d4773f2d5ea47f7761ce0e2",
		addr: "bc1zej7kd3hhar76k3an5jr0t8fgyc47s4lnp4rh8uk4afrlwasuur3qzgewqq",
	},
	{
		name: "p2mr_construction/p2mr_three_leaf_alternative",
		root: "2f6b2c5397b6d68ca18e09a3f05161668ffe93a988582d55c6f07bd5b3329def",
		addr: "bc1z9a4jc5uhkmtgegvwpx3lq5tpv68layaf3pvz64wx7paatvejnhhsv52lcv",
	},
	{
		name: "p2mr_construction/p2mr_duplicate_leaves",
		root: "3ab4f80153012398a7df2df273b0bd3cdb839883320ff06d62e8cc1ecb351ba7",
		addr: "bc1z8260sq2nqy3e3f7l9he88v9a8ndc8xyrxg8lqmtzarxpaje4rwnsxxww7h",
	},
	{
		name: "p2mr_pqc_construction/p2mr_single_leaf_script_tree",
		root: "3bb0db8c6adcd87330a4a8c91be0fe1b23da3c151b6f2fb4f269429c43b8d8bc",
		addr: "bc1z8wcdhrr2mnv8xv9y4ry3hc87rv3a50q4rdhjld8jd9pfcsacmz7qg5szm8",
	},
	{
		name: "p2mr_pqc_construction/p2mr_different_version_leaves",
		root: "1619ce6d22a46dea045c4adf7f5f33d6810d00d0e9c8a4c7ba35db37b915c604",
		addr: "bc1zzcvuumfz53k75pzuft0h7hen66qs6qxsa8y2f3a6xhdn0wg4cczq0h84sj",
	},
	{
		name: "p2mr_pqc_construction/p2mr_simple_lightning_contract",
		root: "495930c64218d5e53531246a2cc07355c65ffe5602fff64e7d83bfe338f51468",
		addr: "bc1zf9vnp3jzrr272df3y34zesrn2hr9lljkqtllvnnaswl7xw84z35qeyun09",
	},
	{
		name: "p2mr_pqc_construction/p2mr_two_leaf_same_version",
		root: "5112b3edfd2c0b717491e9d4888ed2d5dfeaa25115143540e0a08516b68c008c",
		addr: "bc1z2yft8m0a9s9hzay3a82g3rkj6h074gj3z52r2s8q5zz3dd5vqzxqngpk2w",
	},
	{
		name: "p2mr_pqc_construction/p2mr_three_leaf_complex",
		root: "eaf8f557fdb9673de7bb9bad7e7452da9f44a3e65133fdadf2849c55cfb3cf5b",
		addr: "bc1zatu024lah9nnmeamnwkhuazjm205fglx2yelmt0jsjw9tnaneadszq7wg7",
	},
	{
		name: "p2mr_pqc_construction/p2mr_three_leaf_alternative",
		root: "51e3c1151ba73d9efce801837773331bf9030977242f62dfeb6756795f482409",
		addr: "bc1z283uz9gm5u7eal8gqxphwuenr0usxzthyshk9hltvat8jh6gysys28twnc",
	},
}

// TestP2MRAddressVectors checks that every BIP-360 vector Merkle root encodes
// to the vector's address, and that the address decodes back to a mainnet
// AddressP2MR with that root.
func TestP2MRAddressVectors(t *testing.T) {
	t.Parallel()

	for _, v := range p2mrVectorAddresses {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()

			root, err := hex.DecodeString(v.root)
			require.NoError(t, err)

			addr, err := address.NewAddressP2MR(
				root, &chaincfg.MainNetParams,
			)
			require.NoError(t, err)
			require.Equal(t, v.addr, addr.EncodeAddress())
			require.Equal(t, v.addr, addr.String())
			require.Equal(t, root, addr.ScriptAddress())

			decoded, err := address.DecodeAddress(
				v.addr, &chaincfg.MainNetParams,
			)
			require.NoError(t, err)

			p2mr, ok := decoded.(*address.AddressP2MR)
			require.True(t, ok, "decoded to %T", decoded)
			require.Equal(t, byte(2), p2mr.WitnessVersion())
			require.Equal(t, root, p2mr.WitnessProgram())
			require.Equal(t, "bc", p2mr.Hrp())
			require.True(t, p2mr.IsForNet(&chaincfg.MainNetParams))
			require.False(t, p2mr.IsForNet(&chaincfg.TestNet3Params))
			require.False(t, p2mr.IsForNet(
				&chaincfg.RegressionNetParams,
			))
		})
	}
}

// TestP2MRAddressInvalid checks the inputs a P2MR address must refuse.
func TestP2MRAddressInvalid(t *testing.T) {
	t.Parallel()

	// The constructor only takes a 32-byte Merkle root.
	for _, size := range []int{0, 20, 31, 33, 40} {
		_, err := address.NewAddressP2MR(
			make([]byte, size), &chaincfg.MainNetParams,
		)
		require.Error(t, err, "root of %d bytes", size)
	}

	// Witness version 2 programs of other lengths are valid bech32m but
	// are not P2MR, so they stay unsupported.
	for _, addr := range []string{
		// 20-byte program.
		"bc1zqqqsyqcyq5rqwzqfpg9scrgwpugpzysnk9ct2q",
		// 40-byte program.
		"bc1zqqqsyqcyq5rqwzqfpg9scrgwpugpzysnzs23v9ccrydpk8qarc0jqgf" +
			"zyvjz2f38lkwr3n",
	} {
		_, err := address.DecodeAddress(addr, &chaincfg.MainNetParams)
		var lenErr address.UnsupportedWitnessProgLenError
		require.ErrorAs(t, err, &lenErr, addr)
	}

	// Witness version 3 is still unsupported, even with a 32-byte
	// program.
	_, err := address.DecodeAddress(
		"bc1rc5jhzjnlf8pg4mdmhfuvqpvnr2quyd9j7mye5uly6psg9twghu4s0glfcg",
		&chaincfg.MainNetParams,
	)
	var verErr address.UnsupportedWitnessVerError
	require.ErrorAs(t, err, &verErr)
	require.Equal(t, address.UnsupportedWitnessVerError(3), verErr)
}
