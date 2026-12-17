package miniscript

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// testKeyHex is the compressed public key of the secret key 1, key A of the
// rust-miniscript corpora.
const testKeyHex = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f" +
	"2815b16f81798"

// TestDecomposeScript checks the operations a script is split into, in the
// reverse order the decoder reads them.
func TestDecomposeScript(t *testing.T) {
	t.Parallel()

	key, err := hex.DecodeString(testKeyHex)
	require.NoError(t, err)

	tests := []struct {
		name   string
		script string
		want   []scriptOp
	}{{
		name:   "empty",
		script: "",
		want:   nil,
	}, {
		name:   "pk",
		script: "21" + testKeyHex + "ac",
		want: []scriptOp{
			{op: txscript.OP_CHECKSIG, pos: 34},
			{op: txscript.OP_DATA_33, data: key},
		},
	}, {
		name:   "checksigverify",
		script: "21" + testKeyHex + "ad",
		want: []scriptOp{
			{op: txscript.OP_VERIFY, pos: 34},
			{op: txscript.OP_CHECKSIG, pos: 34},
			{op: txscript.OP_DATA_33, data: key},
		},
	}, {
		name:   "checkmultisigverify",
		script: "af",
		want: []scriptOp{
			{op: txscript.OP_VERIFY},
			{op: txscript.OP_CHECKMULTISIG},
		},
	}, {
		name:   "equalverify",
		script: "88",
		want: []scriptOp{
			{op: txscript.OP_VERIFY},
			{op: txscript.OP_EQUAL},
		},
	}, {
		name:   "numequalverify",
		script: "9d",
		want: []scriptOp{
			{op: txscript.OP_VERIFY},
			{op: txscript.OP_NUMEQUAL},
		},
	}, {
		// A VERIFY opcode followed by OP_VERIFY is not mergeable.
		name:   "checksigverify verify",
		script: "ad69",
		want: []scriptOp{
			{op: txscript.OP_VERIFY, pos: 1},
			{op: txscript.OP_VERIFY},
			{op: txscript.OP_CHECKSIG},
		},
	}, {
		name:   "small numbers",
		script: "00516001114c4c" + strings.Repeat("ab", 76),
		want: []scriptOp{
			{
				op:   txscript.OP_PUSHDATA1,
				data: bytes.Repeat([]byte{0xab}, 76),
				pos:  5,
			},
			{op: txscript.OP_DATA_1, data: []byte{0x11}, pos: 3},
			{op: txscript.OP_16, data: []byte{16}, pos: 2},
			{op: txscript.OP_1, data: []byte{1}, pos: 1},
			{op: txscript.OP_0},
		},
	}, {
		name:   "pushdata2",
		script: "4d0001" + strings.Repeat("cd", 256),
		want: []scriptOp{{
			op:   txscript.OP_PUSHDATA2,
			data: bytes.Repeat([]byte{0xcd}, 256),
		}},
	}, {
		name:   "largest pushdata1",
		script: "4cff" + strings.Repeat("ab", 255),
		want: []scriptOp{{
			op:   txscript.OP_PUSHDATA1,
			data: bytes.Repeat([]byte{0xab}, 255),
		}},
	}, {
		name:   "largest pushdata2",
		script: "4dffff" + strings.Repeat("cd", 65535),
		want: []scriptOp{{
			op:   txscript.OP_PUSHDATA2,
			data: bytes.Repeat([]byte{0xcd}, 65535),
		}},
	}, {
		name:   "pushdata4",
		script: "4e00000100" + strings.Repeat("ef", 65536),
		want: []scriptOp{{
			op:   txscript.OP_PUSHDATA4,
			data: bytes.Repeat([]byte{0xef}, 65536),
		}},
	}}
	for _, test := range tests {
		script, err := hex.DecodeString(test.script)
		require.NoError(t, err, test.name)

		ops, err := decomposeScript(script)
		require.NoError(t, err, test.name)
		require.Equal(t, test.want, ops, test.name)
	}
}

// TestDecomposeScriptErrors checks the scripts decomposeScript refuses.
func TestDecomposeScriptErrors(t *testing.T) {
	t.Parallel()

	const (
		malformed  = "malformed script"
		notMinimal = "is not minimal"
		notMerged  = "should be merged"
	)

	tests := []struct {
		name    string
		script  string
		wantErr string
	}{
		{
			name:    "truncated push",
			script:  "21" + testKeyHex[:20],
			wantErr: malformed,
		},
		{
			name:    "truncated pushdata1",
			script:  "4c",
			wantErr: malformed,
		},
		{name: "empty pushdata1", script: "4c00", wantErr: notMinimal},
		{name: "1 as a push", script: "0101", wantErr: notMinimal},
		{name: "16 as a push", script: "0110", wantErr: notMinimal},
		{name: "-1 as a push", script: "0181", wantErr: notMinimal},
		{
			name:    "key in pushdata1",
			script:  "4c21" + testKeyHex,
			wantErr: notMinimal,
		},
		{
			name:    "key in pushdata2",
			script:  "4d2100" + testKeyHex,
			wantErr: notMinimal,
		},
		{
			name:    "75 bytes in pushdata1",
			script:  "4c4b" + strings.Repeat("ab", 75),
			wantErr: notMinimal,
		},
		{
			name:    "76 bytes in pushdata2",
			script:  "4d4c00" + strings.Repeat("ab", 76),
			wantErr: notMinimal,
		},
		{
			name:    "key in pushdata4",
			script:  "4e21000000" + testKeyHex,
			wantErr: notMinimal,
		},
		{
			name:    "256 bytes in pushdata4",
			script:  "4e00010000" + strings.Repeat("ab", 256),
			wantErr: notMinimal,
		},
		{name: "checksig verify", script: "ac69", wantErr: notMerged},
		{
			name:    "checkmultisig verify",
			script:  "ae69",
			wantErr: notMerged,
		},
		{name: "equal verify", script: "8769", wantErr: notMerged},
		{name: "numequal verify", script: "9c69", wantErr: notMerged},

		// The two decomposition failures of Core's miniscript_tests.cpp
		// (src/test/miniscript_tests.cpp:653 and :658 in Core
		// e5c0f0b3eea).
		{
			name: "core non-minimal push",
			script: "0000210232780000feff00ffffffffffff21ff005f00" +
				"ae21ae00000000060602060406564c21023200000609" +
				"00fe00005f00ae21ae00100000060606060606000000" +
				"00000000000000000000000000000000000000000000" +
				"0000000000000000",
			wantErr: notMinimal,
		},
		{
			name: "core non-minimal verify",
			script: "2103a0434d9e47f3c86235477c7b1ae6ae5d3442d49b" +
				"1943c2b752a68e2a47e247c7ac6951",
			wantErr: notMerged,
		},
	}
	for _, test := range tests {
		script, err := hex.DecodeString(test.script)
		require.NoError(t, err, test.name)

		_, err = decomposeScript(script)
		require.ErrorContains(t, err, test.wantErr, test.name)
	}
}

// TestParseScriptNumber checks which pushes are read as numbers, and as which.
func TestParseScriptNumber(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		op   scriptOp
		want int64
		ok   bool
	}{{
		name: "zero",
		op:   scriptOp{op: txscript.OP_0},
		want: 0,
		ok:   true,
	}, {
		name: "one",
		op:   scriptOp{op: txscript.OP_1, data: []byte{1}},
		want: 1,
		ok:   true,
	}, {
		name: "sixteen",
		op:   scriptOp{op: txscript.OP_16, data: []byte{16}},
		want: 16,
		ok:   true,
	}, {
		name: "seventeen",
		op:   scriptOp{op: txscript.OP_DATA_1, data: []byte{0x11}},
		want: 17,
		ok:   true,
	}, {
		name: "sign byte",
		op: scriptOp{
			op:   txscript.OP_DATA_2,
			data: []byte{0x90, 0x00},
		},
		want: 144,
		ok:   true,
	}, {
		name: "largest",
		op: scriptOp{
			op:   txscript.OP_DATA_4,
			data: []byte{0xff, 0xff, 0xff, 0x7f},
		},
		want: 1<<31 - 1,
		ok:   true,
	}, {
		name: "negative",
		op:   scriptOp{op: txscript.OP_DATA_1, data: []byte{0x85}},
		want: -5,
		ok:   true,
	}, {
		name: "five bytes",
		op: scriptOp{
			op:   txscript.OP_DATA_5,
			data: []byte{0x00, 0x00, 0x00, 0x80, 0x00},
		},
	}, {
		name: "padded",
		op: scriptOp{
			op:   txscript.OP_DATA_2,
			data: []byte{0x11, 0x00},
		},
	}, {
		name: "negative zero",
		op:   scriptOp{op: txscript.OP_DATA_1, data: []byte{0x80}},
	}, {
		name: "1negate",
		op:   scriptOp{op: txscript.OP_1NEGATE},
	}, {
		name: "not a push",
		op:   scriptOp{op: txscript.OP_CHECKSIG},
	}}
	for _, test := range tests {
		got, ok := parseScriptNumber(test.op)
		require.Equal(t, test.ok, ok, test.name)
		require.Equal(t, test.want, got, test.name)
	}
}
