package descriptors

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/stretchr/testify/require"
)

// TestVarintLen checks the Bitcoin variable-length-integer byte-length
// boundaries.
func TestVarintLen(t *testing.T) {
	t.Parallel()

	tests := []struct {
		n    uint64
		want int
	}{
		{0, 1},
		{252, 1},
		{253, 3},
		{0xffff, 3},
		{0x10000, 5},
		{0xffffffff, 5},
		{0x100000000, 9},
	}

	for _, tc := range tests {
		require.Equalf(
			t, tc.want, varintLen(tc.n), "varintLen(%d)", tc.n,
		)
	}
}

// TestPushOpcodeSize checks the byte count of the opcode that pushes a script
// of a given size, at the PUSHDATA boundaries.
func TestPushOpcodeSize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		size int
		want int
	}{
		{0, 1},
		{75, 1},
		{76, 2},
		{255, 2},
		{256, 3},
		{0xffff, 3},
		{0x10000, 5},
	}

	for _, tc := range tests {
		require.Equalf(t, tc.want, pushOpcodeSize(tc.size), "pushOpcod"+
			"eSize(%d)", tc.size)
	}
}

// TestWeightVB checks the virtual-byte to weight-unit conversion.
func TestWeightVB(t *testing.T) {
	t.Parallel()

	require.Equal(t, uint64(0), weightVB(0))
	require.Equal(t, uint64(4), weightVB(1))
	require.Equal(t, uint64(140), weightVB(35))
}

// TestMultiNumCost checks the byte cost of the two threshold pushes in a
// multisig script: one byte each while k and n fit in a minimal push, growing
// when either exceeds 16.
func TestMultiNumCost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		k, n int
		want int
	}{
		{1, 1, 2},
		{2, 3, 2},
		{16, 16, 2},
		{17, 16, 3},
		{2, 17, 3},
		{17, 17, 4},
	}

	for _, tc := range tests {
		require.Equalf(t, tc.want, multiNumCost(tc.k, tc.n), "multiNum"+
			"Cost(%d, %d)", tc.k, tc.n)
	}
}

// TestMaxWeightEdges checks the weight of a bare multisig, whose scriptSig
// counts four times, of an uncompressed key in a P2SH, and of a tapscript leaf
// whose witness has 253 elements, where the element count takes three bytes.
func TestMaxWeightEdges(t *testing.T) {
	t.Parallel()

	// 251 keys give 251 signatures or empty elements, which the leaf
	// script and the control block bring to 253.
	leafKeys := make([]string, 251)
	for i := range leafKeys {
		var secret [32]byte
		secret[30], secret[31] = byte((100+i)>>8), byte(100+i)
		_, pub := btcec.PrivKeyFromBytes(secret[:])
		leafKeys[i] = hex.EncodeToString(schnorr.SerializePubKey(pub))
	}

	tests := []struct {
		desc string
		want uint64
	}{{
		// OP_0 <sig>.
		desc: "multi(1," + genCompressed + "," + bipKeyCompressed + ")",
		want: 4 * (1 + 73),
	}, {
		// <sig> <key> <redeem script>.
		desc: "sh(pkh(" + genUncompressed + "))",
		want: 4 * (73 + 66 + 26),
	}, {
		// A three-byte element count, a signature, 250 empty elements,
		// the leaf script and the control block.
		desc: "tr(" + secretFourXOnly + ",multi_a(1," +
			strings.Join(leafKeys, ",") + "))",
		want: 2 + 66 + 250 + 3 + 8536 + 1 + 33,
	}}

	for _, tc := range tests {
		d, err := NewDescriptor(tc.desc)
		require.NoError(t, err)

		weight, err := d.MaxWeightToSatisfy()
		require.NoError(t, err)
		require.Equal(t, tc.want, weight, tc.desc[:16])
	}
}
