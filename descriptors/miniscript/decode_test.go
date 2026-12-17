package miniscript

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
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

// corpusKeySource returns a KeySource that names the keys of the
// rust-miniscript corpora by their letters, and finds them by their HASH160.
func corpusKeySource(ctx Context) KeySource {
	keys := corpusKeys(ctx)
	names := make(map[string]string, len(keys))
	byHash := make(map[string][]byte, len(keys))
	for name, key := range keys {
		names[string(key)] = name
		byHash[string(address.Hash160(key))] = key
	}

	return KeySource{
		Name: func(pubKey []byte) (string, error) {
			if name, ok := names[string(pubKey)]; ok {
				return name, nil
			}
			return hex.EncodeToString(pubKey), nil
		},
		LookupPubKey: func(hash []byte) ([]byte, bool) {
			key, ok := byHash[string(hash)]
			return key, ok
		},
	}
}

// corpusScript returns the script of an expression with the keys of the
// rust-miniscript corpora.
func corpusScript(t *testing.T, expr string, ctx Context) []byte {
	t.Helper()

	node, err := ParseInsane(expr, ctx)
	require.NoError(t, err, expr)
	require.NoError(t, node.ApplyVars(corpusKeyLookup(ctx)), expr)

	script, err := node.Script()
	require.NoError(t, err, expr)

	return script
}

// TestDecodeCorpus decodes the script of every expression of the
// rust-miniscript corpora. Each must decode to an expression with the same
// script, which is sane exactly when the expression is. When the corpus writes
// the expression the way the decoder returns it, the two trees must be the
// same; otherwise, such as for c:and_v(X,Y), which is decoded as and_v(X,c:Y),
// the decoded expression must parse back into its own tree.
func TestDecodeCorpus(t *testing.T) {
	t.Parallel()

	for _, ctx := range []Context{P2WSH, P2TR} {
		keys := corpusKeySource(ctx)
		lookupVar := corpusKeyLookup(ctx)

		same := 0
		vectors := readScriptVectors(t, ctx)
		for _, vector := range vectors {
			script, err := hex.DecodeString(vector.scriptHex)
			require.NoError(t, err, vector.expr)

			sameExpr := requireDecodesLike(
				t, vector.expr, script, ctx, keys, lookupVar,
			)
			if sameExpr {
				same++
			}
		}

		t.Logf("%v: %d scripts decoded, %d to the expression of the "+
			"corpus", ctx, len(vectors), same)
	}
}

// TestDecodeCorpusOtherContexts decodes the script of every expression of the
// rust-miniscript corpora in each context other than its own that parses it,
// and checks it as TestDecodeCorpus does. DecodeInsane takes the script exactly
// when the expression is a valid top level in that context.
func TestDecodeCorpusOtherContexts(t *testing.T) {
	t.Parallel()

	for _, own := range []Context{P2WSH, P2TR} {
		vectors := readScriptVectors(t, own)
		for _, ctx := range []Context{P2WSH, P2TR, Legacy} {
			if ctx == own {
				continue
			}

			keys := corpusKeySource(ctx)
			lookupVar := corpusKeyLookup(ctx)
			decoded, refused := 0, 0
			for _, vector := range vectors {
				parsed, err := ParseInsane(vector.expr, ctx)
				if err != nil {
					continue
				}
				err = parsed.ApplyVars(lookupVar)
				require.NoError(t, err, vector.expr)
				script, err := parsed.Script()
				require.NoError(t, err, vector.expr)

				if parsed.IsValidTopLevel() != nil {
					_, err = DecodeInsane(script, ctx, keys)
					require.Error(t, err, vector.expr)
					refused++

					continue
				}
				requireDecodesLike(
					t, vector.expr, script, ctx, keys,
					lookupVar,
				)
				decoded++
			}
			require.NotZero(t, decoded)
			t.Logf("%v corpus in %v: %d scripts decoded, %d not "+
				"a valid top level", own, ctx, decoded, refused)
		}
	}
}

// requireDecodesLike decodes script, the script of expr in ctx, and checks it
// the way TestDecodeCorpus describes. It returns whether the decoded
// expression is written as expr is.
func requireDecodesLike(t *testing.T, expr string, script []byte, ctx Context,
	keys KeySource, lookupVar func(string) ([]byte, error)) bool {

	t.Helper()

	node, err := DecodeInsane(script, ctx, keys)
	require.NoError(t, err, expr)

	decodedScript, err := node.Script()
	require.NoError(t, err, expr)
	require.Equal(t, script, decodedScript, expr)

	_, parseErr := Parse(expr, ctx)
	_, decodeErr := Decode(script, ctx, keys)
	require.Equal(
		t, parseErr == nil, decodeErr == nil,
		"%s: Parse says %v, Decode says %v", expr, parseErr, decodeErr,
	)

	parsed, err := ParseInsane(expr, ctx)
	require.NoError(t, err, expr)
	require.NoError(t, parsed.ApplyVars(lookupVar), expr)
	if parsed.String() == node.String() {
		require.Equal(t, parsed, node, expr)
		return true
	}

	reparsed, err := ParseInsane(node.String(), ctx)
	require.NoError(t, err, expr)
	require.NoError(t, reparsed.ApplyVars(lookupVar), expr)
	require.Equal(t, reparsed, node, expr)

	return false
}

// TestDecodeExpressionCorpora decodes the script of every expression of the
// corpora that hold expressions alone, testdata/*.txt, which are also BIP379's
// test vectors, in each context that parses it, and checks it as
// TestDecodeCorpus does. DecodeInsane takes the script exactly when the
// expression is a valid top level, which ParseInsane does not check.
func TestDecodeExpressionCorpora(t *testing.T) {
	t.Parallel()

	files := []string{
		"valid_from_alloy.txt", "valid_8f1e8_from_alloy.txt",
		"malleable_from_alloy.txt", "conflict_from_alloy.txt",
		"edge_cases.txt", "opcodes.txt",
	}
	for _, ctx := range []Context{P2WSH, P2TR, Legacy} {
		keys := corpusKeySource(ctx)
		lookupVar := corpusKeyLookup(ctx)

		decoded, refused := 0, 0
		for _, file := range files {
			content, err := os.ReadFile("testdata/" + file)
			require.NoError(t, err)

			lines := strings.Split(string(content), "\n")
			for _, line := range lines {
				fields := strings.Fields(line)
				if len(fields) == 0 {
					continue
				}
				expr := fields[0]

				// Most of them do not parse in Tapscript,
				// which has no multi, and some not in
				// Legacy, which has no or_i and no d:.
				parsed, err := ParseInsane(expr, ctx)
				if err != nil {
					continue
				}
				err = parsed.ApplyVars(lookupVar)
				require.NoError(t, err, expr)
				script, err := parsed.Script()
				require.NoError(t, err, expr)

				if parsed.IsValidTopLevel() != nil {
					_, err = DecodeInsane(script, ctx, keys)
					require.Error(t, err, expr)
					refused++

					continue
				}
				requireDecodesLike(
					t, expr, script, ctx, keys, lookupVar,
				)
				decoded++
			}
		}
		require.NotZero(t, decoded)
		t.Logf("%v: %d scripts decoded, %d not a valid top level", ctx,
			decoded, refused)
	}
}

// TestDecode checks the expressions a few scripts decode to, including the
// choices Core makes among expressions with the same script.
func TestDecode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		expr string
		ctx  Context
		want string
	}{
		{expr: "pk(A)", want: "pk(A)"},
		{expr: "pkh(A)", want: "pkh(A)"},
		{
			expr: "and_v(v:pk(A),older(144))",
			want: "and_v(v:pk(A),older(144))",
		},
		// For these two, Core decodes the script to another
		// expression with the same script, as its decodescript shows
		// in Core e5c0f0b3eea. It leaves the and_v outside the c:, and
		// it nests a chain of and_v to the left.
		{
			expr: "c:and_v(v:pk(A),pk_k(B))",
			want: "and_v(v:pk(A),pk(B))",
		},
		{
			expr: "and_v(v:pk(A),and_v(v:older(1),after(1)))",
			want: "and_v(and_v(v:pk(A),v:older(1)),after(1))",
		},
		{expr: "and_v(v:pk(A),1)", want: "tv:pk(A)"},
		{expr: "or_i(0,pk(A))", want: "l:pk(A)"},
		{expr: "or_i(pk(A),0)", want: "u:pk(A)"},
		{
			expr: "andor(pk(A),pk(B),0)",
			want: "and_n(pk(A),pk(B))",
		},
		{
			expr: "or_d(pk(A),and_v(v:pk(B),older(1000)))",
			want: "or_d(pk(A),and_v(v:pk(B),older(1000)))",
		},
		{
			expr: "thresh(2,pk(A),s:pk(B),a:pkh(C))",
			want: "thresh(2,pk(A),s:pk(B),a:pkh(C))",
		},
		{
			expr: "multi(2,A,B,C)",
			want: "multi(2,A,B,C)",
		},
		{
			expr: "and_v(v:multi_a(2,A,B,C),after(500000000))",
			ctx:  P2TR,
			want: "and_v(v:multi_a(2,A,B,C),after(500000000))",
		},
		{
			expr: "sortedmulti_a(1,B,A)",
			ctx:  P2TR,
			want: "multi_a(1,A,B)",
		},
		{
			// d: is u in Tapscript, as Core has it, so thresh
			// takes it here, where rust-miniscript refuses it.
			expr: "thresh(2,dv:older(42),s:pk(A),s:pk(B))",
			ctx:  P2TR,
			want: "thresh(2,dv:older(42),s:pk(A),s:pk(B))",
		},
		{expr: "pk(A)", ctx: Legacy, want: "pk(A)"},
		{
			expr: "and_v(vc:pk_h(A),sha256(" +
				strings.Repeat("ab", 32) + "))",
			ctx: Legacy,
			want: "and_v(v:pkh(A),sha256(" +
				strings.Repeat("ab", 32) + "))",
		},
	}
	for _, test := range tests {
		script := corpusScript(t, test.expr, test.ctx)

		keys := corpusKeySource(test.ctx)
		node, err := DecodeInsane(script, test.ctx, keys)
		require.NoError(t, err, test.expr)
		require.Equal(t, test.want, node.String(), test.expr)

		decodedScript, err := node.Script()
		require.NoError(t, err, test.expr)
		require.Equal(t, script, decodedScript, test.expr)
	}
}

// TestDecodeKeySource checks how keys are named and found. A key is named by
// its hex encoding by default and by KeySource.Name when it is set, once, and
// no two keys get the same name. The key of a pk_h is only found through
// KeySource.LookupPubKey.
func TestDecodeKeySource(t *testing.T) {
	t.Parallel()

	keyA, err := hex.DecodeString(testKeyHex)
	require.NoError(t, err)
	script := corpusScript(t, "and_v(v:pk(A),pkh(B))", P2WSH)
	keyB := corpusKeys(P2WSH)["B"]

	// The zero value names keys by their hex, and fails on a pk_h.
	_, err = Decode(script, P2WSH, KeySource{})
	require.ErrorContains(t, err, "needs KeySource.LookupPubKey")

	lookup := func(hash []byte) ([]byte, bool) {
		if bytes.Equal(hash, address.Hash160(keyB)) {
			return keyB, true
		}
		return nil, false
	}
	node, err := Decode(script, P2WSH, KeySource{LookupPubKey: lookup})
	require.NoError(t, err)
	keyBHex := hex.EncodeToString(keyB)
	wantExpr := "and_v(v:pk(" + testKeyHex + "),pkh(" + keyBHex + "))"
	require.Equal(t, wantExpr, node.String())
	require.Equal(t, []string{testKeyHex, keyBHex}, node.Keys())

	// The decoded expression carries the key values, so it has a script
	// without ApplyVars.
	decodedScript, err := node.Script()
	require.NoError(t, err)
	require.Equal(t, script, decodedScript)

	// Name names both, the key of the pk_h once LookupPubKey found it.
	var named [][]byte
	node, err = Decode(script, P2WSH, KeySource{
		Name: func(pubKey []byte) (string, error) {
			named = append(named, pubKey)
			return "key" + string(rune('0'+len(named))), nil
		},
		LookupPubKey: lookup,
	})
	require.NoError(t, err)
	require.Equal(t, "and_v(v:pk(key2),pkh(key1))", node.String())
	require.Equal(t, [][]byte{keyB, keyA}, named)

	// A key Name refuses fails the decoding.
	errRefused := errors.New("refused")
	_, err = Decode(script, P2WSH, KeySource{
		Name: func([]byte) (string, error) {
			return "", errRefused
		},
		LookupPubKey: lookup,
	})
	require.ErrorIs(t, err, errRefused)

	// So does a name Parse cannot read back.
	for _, name := range []string{"", "A(B", "A)B", "A,B", "A:B"} {
		_, err = Decode(script, P2WSH, KeySource{
			Name: func([]byte) (string, error) {
				return name, nil
			},
			LookupPubKey: lookup,
		})
		require.ErrorContains(t, err, "cannot read back", name)
	}

	// Name is called once for each distinct key, so a key that appears
	// twice gets one name, even from a Name that gives a new one on every
	// call, and IsSane sees it repeated.
	dupScript, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_2).AddData(keyA).AddData(keyA).
		AddOp(txscript.OP_2).AddOp(txscript.OP_CHECKMULTISIG).Script()
	require.NoError(t, err)
	calls := 0
	_, err = Decode(dupScript, P2WSH, KeySource{
		Name: func([]byte) (string, error) {
			calls++
			return "key" + strconv.Itoa(calls), nil
		},
	})
	require.ErrorContains(t, err, "duplicate key key1")
	require.Equal(t, 1, calls)

	// Two keys that get the same name fail the decoding, since the
	// expression would hold one key where the script has two.
	_, err = Decode(script, P2WSH, KeySource{
		Name: func([]byte) (string, error) {
			return "key", nil
		},
		LookupPubKey: lookup,
	})
	require.ErrorContains(t, err, `are both named "key"`)

	// Keys are opaque, as in Parse, so a key that is not a point decodes.
	// Core's decoder refuses a 33-byte key that does not start with 02 or
	// 03, and rust-miniscript any key that is not a point, which a caller
	// can refuse through Name.
	notPoint := "05" + strings.Repeat("11", 32)
	notPointScript, err := hex.DecodeString("21" + notPoint + "ac")
	require.NoError(t, err)
	node, err = Decode(notPointScript, P2WSH, KeySource{})
	require.NoError(t, err)
	require.Equal(t, "pk("+notPoint+")", node.String())

	errNotPoint := errors.New("not a point")
	_, err = Decode(notPointScript, P2WSH, KeySource{
		Name: func(pubKey []byte) (string, error) {
			if pubKey[0] != 0x02 && pubKey[0] != 0x03 {
				return "", errNotPoint
			}

			return hex.EncodeToString(pubKey), nil
		},
	})
	require.ErrorIs(t, err, errNotPoint)
}

// TestDecodeCopies checks that a decoded expression holds no reference to the
// script or to a key LookupPubKey returned, and that LookupPubKey is handed a
// copy of the hash and Name a copy of each key, so a caller may reuse all of
// these buffers.
func TestDecodeCopies(t *testing.T) {
	t.Parallel()

	expr := "and_v(v:pk(A),and_v(v:pkh(B),sha256(" +
		strings.Repeat("ab", 32) + ")))"
	script := corpusScript(t, expr, P2WSH)
	original := bytes.Clone(script)

	keyB := bytes.Clone(corpusKeys(P2WSH)["B"])
	node, err := Decode(script, P2WSH, KeySource{
		Name: func(pubKey []byte) (string, error) {
			name := hex.EncodeToString(pubKey)
			clear(pubKey)

			return name, nil
		},
		LookupPubKey: func(hash []byte) ([]byte, bool) {
			found := bytes.Equal(hash, address.Hash160(keyB))
			clear(hash)

			return keyB, found
		},
	})
	require.NoError(t, err)
	require.Equal(t, original, script)

	clear(script)
	clear(keyB)
	decodedScript, err := node.Script()
	require.NoError(t, err)
	require.Equal(t, original, decodedScript)
}

// TestDecodeSanity checks that DecodeInsane returns the expressions that are
// valid as a script but not sane, and that Decode refuses them.
func TestDecodeSanity(t *testing.T) {
	t.Parallel()

	keyA := corpusKeys(P2WSH)["A"]
	dupScript, err := txscript.NewScriptBuilder().
		AddData(keyA).AddOp(txscript.OP_CHECKSIGVERIFY).
		AddData(keyA).AddOp(txscript.OP_CHECKSIG).Script()
	require.NoError(t, err)

	tests := []struct {
		expr    string
		script  []byte
		wantErr string
	}{
		{expr: "1", wantErr: "does not need signature"},
		{
			// ApplyVars refuses the repeated key, so the script is
			// built by hand.
			expr:    "and_v(v:pk(A),pk(A))",
			script:  dupScript,
			wantErr: "duplicate key A",
		},
		{expr: "or_i(older(1),older(2))", wantErr: "malleable"},
		{
			expr: "and_b(after(1),a:and_b(after(500000000)," +
				"a:pk(A)))",
			wantErr: "time locks",
		},
		{expr: "and_v(v:pk(A),older(144))"},
	}
	for _, test := range tests {
		script := test.script
		if script == nil {
			script = corpusScript(t, test.expr, P2WSH)
		}

		node, err := DecodeInsane(script, P2WSH, corpusKeySource(P2WSH))
		require.NoError(t, err, test.expr)
		require.Equal(t, test.expr, node.String())

		_, err = Decode(script, P2WSH, corpusKeySource(P2WSH))
		if test.wantErr == "" {
			require.NoError(t, err, test.expr)
			continue
		}
		require.ErrorContains(t, err, test.wantErr, test.expr)
	}
}

// TestDecodeDuplicateKeys checks that a whole multi with a repeated key, as a
// descriptor may hold, is refused by Decode, and taken by DecodeInsane and then
// by IsSane once AllowDuplicateKeys allows it, as with ParseInsane.
func TestDecodeDuplicateKeys(t *testing.T) {
	t.Parallel()

	keyA := corpusKeys(P2WSH)["A"]
	script, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_1).AddData(keyA).AddData(keyA).
		AddOp(txscript.OP_2).AddOp(txscript.OP_CHECKMULTISIG).Script()
	require.NoError(t, err)

	_, err = Decode(script, P2WSH, corpusKeySource(P2WSH))
	require.ErrorContains(t, err, "duplicate key A")

	node, err := DecodeInsane(script, P2WSH, corpusKeySource(P2WSH))
	require.NoError(t, err)
	require.Equal(t, "multi(1,A,A)", node.String())
	require.NoError(t, node.AllowDuplicateKeys())
	require.NoError(t, node.IsSane())
}

// TestDecodeErrors checks the scripts the decoder refuses, and why.
func TestDecodeErrors(t *testing.T) {
	t.Parallel()

	keyA := testKeyHex
	keyB := hex.EncodeToString(corpusKeys(P2WSH)["B"])
	xOnlyA := hex.EncodeToString(corpusKeys(P2TR)["A"])
	hashA := hex.EncodeToString(address.Hash160(corpusKeys(P2WSH)["A"]))
	pkhA := "76a914" + hashA + "88ac"

	lookupKey := func(key []byte) KeySource {
		return KeySource{
			LookupPubKey: func([]byte) ([]byte, bool) {
				return key, true
			},
		}
	}

	tests := []struct {
		name    string
		ctx     Context
		script  string
		keys    *KeySource
		wantErr string
	}{
		{
			name:   "unknown context 3",
			ctx:    Context(3),
			script: "21" + keyA + "ac",
			wantErr: "cannot decode a script in an unknown " +
				"context 3",
		},
		{
			name:    "unknown context 255",
			ctx:     Context(255),
			script:  "21" + keyA + "ac",
			wantErr: "unknown context 255",
		},
		{
			name:    "too large",
			script:  strings.Repeat("51", 3601),
			wantErr: "maximum script size of 3600",
		},
		{
			name:    "too large for a redeem script",
			ctx:     Legacy,
			script:  strings.Repeat("51", 521),
			wantErr: "maximum script size of 520",
		},
		{
			name:    "too large for a leaf",
			ctx:     P2TR,
			script:  strings.Repeat("51", 10001),
			wantErr: "maximum script size of 10000",
		},
		{
			name:    "empty",
			script:  "",
			wantErr: "starts in the middle of an expression",
		},
		{
			name:    "left over",
			script:  "7c21" + keyA + "ac",
			wantErr: "not part of the expression",
		},
		{
			name:    "not an expression",
			script:  "6a",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "hash without size check",
			script:  "a914" + hashA + "87",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "hash of the wrong size",
			script:  "82012088a814" + hashA + "87",
			wantErr: "is not the end of an expression",
		},
		{
			name: "ripemd160 of 32 bytes",
			script: "82012088a620" + strings.Repeat("ab", 32) +
				"87",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "hash256 of 20 bytes",
			script:  "82012088aa14" + hashA + "87",
			wantErr: "is not the end of an expression",
		},
		{
			name: "hash160 of 32 bytes",
			script: "82012088a920" + strings.Repeat("ab", 32) +
				"87",
			wantErr: "is not the end of an expression",
		},
		{
			name: "hash whose size check is dropped",
			script: "8201208775a820" + strings.Repeat("ab", 32) +
				"87",
			wantErr: "is not the end of an expression",
		},
		{
			name: "hash with an OP_NUMEQUALVERIFY size check",
			script: "8201209da820" + strings.Repeat("ab", 32) +
				"87",
			wantErr: "is not the end of an expression",
		},
		{
			name: "hash with a size check of 31 bytes",
			script: "82011f88a820" + strings.Repeat("ab", 32) +
				"87",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "zero time lock",
			script:  "00b2",
			wantErr: "n must 1 ≤ n < 2^31",
		},
		{
			name:    "negative time lock",
			script:  "0185b2",
			wantErr: "must be an unsigned integer",
		},
		{
			name:    "five byte time lock",
			script:  "050000008000b2",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "five byte time lock in after",
			script:  "050000008000b1",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "padded number",
			script:  "021100b2",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "multi threshold above the key count",
			script:  "5321" + keyA + "21" + keyB + "52ae",
			wantErr: "k must 1 ≤ k ≤ n",
		},
		{
			name:    "multi key count above the keys",
			script:  "5121" + keyA + "55ae",
			wantErr: "not preceded by a key count and as many keys",
		},
		{
			name:    "multi with a negative key count",
			script:  "5121" + keyA + "0182ae",
			wantErr: "not preceded by a key count and as many keys",
		},
		{
			name:    "multi without a threshold",
			script:  "7621" + keyA + "51ae",
			wantErr: "are not preceded by a threshold",
		},
		{
			name: "multi with 21 keys",
			script: "51" + strings.Repeat("21"+keyA, 21) +
				"0115ae",
			wantErr: "cannot exceed 20",
		},
		{
			name:    "multi in Tapscript",
			ctx:     P2TR,
			script:  "5120" + xOnlyA + "51ae",
			wantErr: "multi is not allowed in the P2TR context",
		},
		{
			name:    "multi_a in P2WSH",
			script:  "21" + keyA + "ac519c",
			wantErr: "multi_a is not allowed in the P2WSH context",
		},
		{
			name:    "multi_a without a threshold",
			ctx:     P2TR,
			script:  "20" + xOnlyA + "ac769c",
			wantErr: "is not preceded by a threshold",
		},

		// The three multi_a decoding failures of Core's
		// miniscript_tests.cpp (src/test/miniscript_tests.cpp:597 in
		// Core e5c0f0b3eea), with no key at all, no key before an
		// OP_CHECKSIGADD, and no key before the OP_CHECKSIG.
		{
			name:    "multi_a without keys",
			ctx:     P2TR,
			script:  "ac519c",
			wantErr: "is not the end of an expression",
		},
		{
			name: "multi_a without a key before an OP_CHECKSIGADD",
			ctx:  P2TR,
			script: "ba20c6047f9441ed7d6d3045406e95c07cd85c778e4b" +
				"8cef3ca7abac09b95c709ee5ba519c",
			wantErr: "is not preceded by keys",
		},
		{
			name: "multi_a without a key before the OP_CHECKSIG",
			ctx:  P2TR,
			script: "ac2079be667ef9dcbbac55a06295ce870b07029bfcdb" +
				"2dce28d959f2815b16f81798ac20c6047f9441ed7d6d" +
				"3045406e95c07cd85c778e4b8cef3ca7abac09b95c70" +
				"9ee5ba519c",
			wantErr: "starts in the middle of an expression",
		},
		{
			name:    "x-only key in P2WSH",
			script:  "20" + xOnlyA + "ac",
			wantErr: "keys are 33 bytes long in the P2WSH context",
		},
		{
			name:    "compressed key in Tapscript",
			ctx:     P2TR,
			script:  "21" + keyA + "ac",
			wantErr: "keys are 32 bytes long in the P2TR context",
		},
		{
			name:    "pk_h without a lookup",
			script:  pkhA,
			keys:    &KeySource{},
			wantErr: "needs KeySource.LookupPubKey",
		},
		{
			name:   "pk_h of an unknown key",
			script: pkhA,
			keys: &KeySource{
				LookupPubKey: func([]byte) ([]byte, bool) {
					return nil, false
				},
			},
			wantErr: "is unknown",
		},
		{
			name:    "pk_h of the wrong key",
			script:  pkhA,
			keys:    ptr(lookupKey(corpusKeys(P2WSH)["B"])),
			wantErr: "does not have the HASH160",
		},
		{
			name:    "pk_h of a key of the wrong length",
			script:  pkhA,
			keys:    ptr(lookupKey(corpusKeys(P2TR)["A"])),
			wantErr: "is 32 bytes long",
		},
		{
			name:    "pk_h of a hash of 32 bytes",
			script:  "76a920" + strings.Repeat("ab", 32) + "88ac",
			keys:    ptr(lookupKey(corpusKeys(P2WSH)["A"])),
			wantErr: "is not the end of an expression",
		},
		{
			name:    "pk_h without OP_DUP",
			script:  "51a914" + hashA + "88ac",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "badly typed",
			script:  "5121" + keyA + "ac",
			wantErr: "expected to have type V",
		},
		{
			name:    "top level of type V",
			script:  "21" + keyA + "ad",
			wantErr: "expected to have type B",
		},
		{
			name:    "top level of type K",
			script:  "21" + keyA,
			wantErr: "expected to have type B",
		},
		{
			name:    "c: on a key under another wrapper",
			script:  "21" + keyA + "92ac",
			wantErr: "`pk_k` expected to have type B",
		},
		{
			name:    "or_i in a redeem script",
			ctx:     Legacy,
			script:  "6321" + keyA + "ac6721" + keyB + "ac68",
			wantErr: "or_i (and the u: and l: wrappers",
		},
		{
			name:    "d: in a redeem script",
			ctx:     Legacy,
			script:  "766351b26968",
			wantErr: "the d: wrapper is malleable",
		},
		{
			name: "uncompressed key in a redeem script",
			ctx:  Legacy,
			script: "41" +
				"0479be667ef9dcbbac55a06295ce870b07029bfcdb2d" +
				"ce28d959f2815b16f81798483ada7726a3c4655da4fb" +
				"fc0e1108a8fd17b448a68554199c47d08ffb10d4b8ac",
			wantErr: "is not the end of an expression",
		},
		{
			name:    "thresh without sub expressions",
			script:  "5187",
			wantErr: "is not the end of an expression",
		},
		{
			name: "zero threshold",
			script: "21" + keyA + "ac7c21" + keyB +
				"ac930087",
			wantErr: "k must 1 ≤ k ≤ n",
		},
		{
			name:    "OP_IF without OP_DUP",
			script:  "6321" + keyA + "ac68",
			wantErr: "is not the start of an OP_IF block",
		},
		{
			name:    "OP_IF after another opcode than OP_DUP",
			script:  "516351b26968",
			wantErr: "is not the start of an OP_IF block",
		},
		{
			name:    "j: without OP_SIZE",
			script:  "51926321" + keyA + "ac68",
			wantErr: "is not the start of an OP_IF block",
		},
		{
			name: "a: without OP_TOALTSTACK",
			script: "21" + keyA + "ac7c21" + keyB +
				"ac6c9a",
			wantErr: "is not the OP_TOALTSTACK of an a: wrapper",
		},
		{
			name: "s: without OP_SWAP",
			script: "21" + keyA + "ac6b21" + keyB +
				"ac9a",
			wantErr: "is not the OP_SWAP of an s: wrapper",
		},
		{
			name: "OP_ELSE without OP_IF",
			script: "7c21" + keyA + "6721" + keyB +
				"ac68",
			wantErr: "is not the OP_IF of an or_i",
		},
		{
			name: "core non-minimal verify",
			script: "2103a0434d9e47f3c86235477c7b1ae6ae5d3442d49b" +
				"1943c2b752a68e2a47e247c7ac6951",
			wantErr: "should be merged",
		},
	}
	for _, test := range tests {
		script, err := hex.DecodeString(test.script)
		require.NoError(t, err, test.name)

		keys := corpusKeySource(test.ctx)
		if test.keys != nil {
			keys = *test.keys
		}

		_, err = DecodeInsane(script, test.ctx, keys)
		require.ErrorContains(t, err, test.wantErr, test.name)
	}
}

// ptr returns a pointer to v.
func ptr[T any](v T) *T {
	return &v
}

// TestDecodeDepth checks that the decoder refuses a script for nesting too
// deep exactly when ParseInsane refuses its expression, with a pk and a pkh,
// which Parse counts as one level each, and with an older, and that it refuses
// up to the 10000 bytes of a Tapscript leaf of n: wrappers by the same check
// rather than crashing a recursive pass.
func TestDecodeDepth(t *testing.T) {
	t.Parallel()

	const tooDeep = "maximum nesting depth"
	keyA := corpusKeys(P2TR)["A"]
	keyHex := hex.EncodeToString(keyA)
	hashHex := hex.EncodeToString(address.Hash160(keyA))
	leaves := []struct {
		expr   string
		script string
	}{
		{expr: "pk(A)", script: "20" + keyHex + "ac"},
		{expr: "pkh(A)", script: "76a914" + hashHex + "88ac"},
		{expr: "older(1)", script: "51b2"},
	}
	keys := corpusKeySource(P2TR)
	for _, leaf := range leaves {
		// With its leaf, an expression of maxNestingDepth-1 wrappers is
		// as deep as Parse allows.
		for n := maxNestingDepth - 2; n <= maxNestingDepth; n++ {
			expr := strings.Repeat("n", n) + ":" + leaf.expr
			script, err := hex.DecodeString(
				leaf.script + strings.Repeat("92", n),
			)
			require.NoError(t, err)

			_, parseErr := ParseInsane(expr, P2TR)
			node, err := DecodeInsane(script, P2TR, keys)
			if n == maxNestingDepth {
				require.ErrorContains(t, parseErr, tooDeep)
				require.ErrorContains(t, err, tooDeep)

				continue
			}
			require.NoError(t, parseErr, expr)
			require.NoError(t, err, expr)
			require.Equal(t, expr, node.String())
		}
	}

	script, err := hex.DecodeString(
		"20" + keyHex + "ac" + strings.Repeat("92", 9966),
	)
	require.NoError(t, err)
	_, err = DecodeInsane(script, P2TR, keys)
	require.ErrorContains(t, err, tooDeep)
}

// limitKeys returns the keys K1, K2, ... of BIP379's limit vectors, the public
// keys of the secret keys 1, 2, ..., for ApplyVars and for decoding.
func limitKeys(ctx Context) (func(string) ([]byte, error), KeySource) {
	key := func(n int) []byte {
		var secret [32]byte
		secret[30], secret[31] = byte(n>>8), byte(n)
		_, pub := btcec.PrivKeyFromBytes(secret[:])
		if ctx == P2TR {
			return schnorr.SerializePubKey(pub)
		}

		return pub.SerializeCompressed()
	}

	names := make(map[string]string)
	byHash := make(map[string][]byte)
	for n := 1; n <= 300; n++ {
		pubKey := key(n)
		names[string(pubKey)] = "K" + strconv.Itoa(n)
		byHash[string(address.Hash160(pubKey))] = pubKey
	}

	lookupVar := func(identifier string) ([]byte, error) {
		n, err := strconv.Atoi(strings.TrimPrefix(identifier, "K"))
		if err != nil || !strings.HasPrefix(identifier, "K") {
			return nil, nil
		}

		return key(n), nil
	}
	keys := KeySource{
		Name: func(pubKey []byte) (string, error) {
			return names[string(pubKey)], nil
		},
		LookupPubKey: func(hash []byte) ([]byte, bool) {
			pubKey, ok := byHash[string(hash)]
			return pubKey, ok
		},
	}

	return lookupVar, keys
}

// TestDecodeLimits decodes BIP379's limit vectors, each an expression at a
// resource limit or one past it, so that the limits hold for a script as they
// hold for its expression. Decode agrees with Parse on each P2WSH one, and the
// script one byte over the size limit is refused by DecodeInsane already, as
// IsValidTopLevel refuses its expression. The two Tapscript ones do not decode
// at all, as the decoder nests their chain of and_v to the left, as Core does,
// deeper than the nesting limit, and rust-miniscript refuses them the same
// way.
func TestDecodeLimits(t *testing.T) {
	t.Parallel()

	files := []struct {
		ctx  Context
		path string
	}{
		{ctx: P2WSH, path: "testdata/limits.txt"},
		{ctx: P2TR, path: "testdata/limits_tap.txt"},
	}
	for _, file := range files {
		lookupVar, keys := limitKeys(file.ctx)

		content, err := os.ReadFile(file.path)
		require.NoError(t, err)

		lines := strings.Split(strings.TrimSpace(string(content)), "\n")
		for _, line := range lines {
			fields := strings.Fields(line)
			require.Len(t, fields, 3, line)
			expr, verdict := fields[0], fields[2]
			name := file.path + " " + fields[1] + " " + verdict

			parsed, err := ParseInsane(expr, file.ctx)
			require.NoError(t, err, name)
			require.NoError(t, parsed.ApplyVars(lookupVar), name)
			script, err := parsed.Script()
			require.NoError(t, err, name)

			_, err = Parse(expr, file.ctx)
			require.Equal(
				t, verdict == "within", err == nil,
				"%s: %v", name, err,
			)

			switch {
			case file.ctx == P2TR:
				_, err := DecodeInsane(script, file.ctx, keys)
				require.ErrorContains(
					t, err, "maximum nesting depth", name,
				)

			case parsed.IsValidTopLevel() != nil:
				_, err := DecodeInsane(script, file.ctx, keys)
				require.ErrorContains(
					t, err, "maximum script size", name,
				)

			default:
				requireDecodesLike(
					t, expr, script, file.ctx, keys,
					lookupVar,
				)
			}
		}
	}
}

// TestDecodeLargeScripts decodes Tapscript leaves much larger than the
// corpora's, a multi_a of more than 20 keys and and_b chains of 99, 110 and 200
// keys, as Core's miniscript_tests.cpp has them, and the largest multi_a a leaf
// holds here, 294 keys in 9998 bytes. A multi_a of 295 keys takes more than the
// 10000 bytes of a leaf, and only its script can be built.
func TestDecodeLargeScripts(t *testing.T) {
	t.Parallel()

	lookupVar, keys := limitKeys(P2TR)
	keyList := func(n int) string {
		names := make([]string, n)
		for i := range names {
			names[i] = "K" + strconv.Itoa(i+1)
		}

		return strings.Join(names, ",")
	}
	andB := func(n int) string {
		var b strings.Builder
		for i := 1; i < n; i++ {
			b.WriteString("and_b(pk(K" + strconv.Itoa(i) + "),a:")
		}
		b.WriteString("pk(K" + strconv.Itoa(n) + ")")
		b.WriteString(strings.Repeat(")", n-1))

		return b.String()
	}

	for _, expr := range []string{
		"multi_a(1," + keyList(21) + ")",
		andB(99), andB(110), andB(200),
		"multi_a(1," + keyList(294) + ")",
	} {
		parsed, err := Parse(expr, P2TR)
		require.NoError(t, err, expr)
		require.NoError(t, parsed.ApplyVars(lookupVar), expr)
		script, err := parsed.Script()
		require.NoError(t, err, expr)

		requireDecodesLike(t, expr, script, P2TR, keys, lookupVar)
	}

	var script []byte
	for i := 1; i <= 295; i++ {
		key, err := lookupVar("K" + strconv.Itoa(i))
		require.NoError(t, err)

		op := byte(txscript.OP_CHECKSIGADD)
		if i == 1 {
			op = txscript.OP_CHECKSIG
		}
		script = append(script, txscript.OP_DATA_32)
		script = append(append(script, key...), op)
	}
	script = append(script, txscript.OP_1, txscript.OP_NUMEQUAL)

	_, err := DecodeInsane(script, P2TR, keys)
	require.ErrorContains(t, err, "maximum script size of 10000")
}

// TestDecodeRustVectors decodes the scripts of testdata/decoded_from_rust.tsv
// and decoded_from_rust_tap.tsv, which hold what rust-miniscript decodes them
// to (see testdata/README.md), and expects the same expression and the same
// sanity, or a refusal where rust refuses.
func TestDecodeRustVectors(t *testing.T) {
	t.Parallel()

	files := []struct {
		ctx  Context
		path string
	}{
		{ctx: P2WSH, path: "testdata/decoded_from_rust.tsv"},
		{ctx: P2TR, path: "testdata/decoded_from_rust_tap.tsv"},
	}
	for _, file := range files {
		keys := corpusKeySource(file.ctx)

		content, err := os.ReadFile(file.path)
		require.NoError(t, err)

		decoded, refused := 0, 0
		lines := strings.Split(strings.TrimSpace(string(content)), "\n")
		for _, line := range lines {
			fields := strings.Split(line, "\t")
			script, err := hex.DecodeString(fields[0])
			require.NoError(t, err, line)

			node, err := DecodeInsane(script, file.ctx, keys)
			if len(fields) == 2 && fields[1] == "ERR" {
				require.Error(t, err, line)
				refused++

				continue
			}
			require.Len(t, fields, 3, line)
			require.NoError(t, err, line)

			want, err := ParseInsane(fields[1], file.ctx)
			require.NoError(t, err, line)
			require.Equal(t, want.String(), node.String(), line)

			_, err = Decode(script, file.ctx, keys)
			require.Equal(
				t, fields[2] == "sane", err == nil,
				"%s: %v", line, err,
			)
			decoded++
		}
		require.NotZero(t, decoded)
		require.NotZero(t, refused)
	}
}

// TestDecodeCoreVectors decodes the scripts of the fixed tests of Core's
// miniscript_tests.cpp (testdata/tests_from_core.tsv) in both contexts. Core
// decodes the script of every valid one and checks that it encodes back to
// the same script, and so does this test. Where Core gives the script, the
// one Script builds must be the same.
func TestDecodeCoreVectors(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile("testdata/tests_from_core.tsv")
	require.NoError(t, err)

	hexKey := regexp.MustCompile(`\b0[23][0-9a-f]{64}\b`)
	decoded := 0
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	for _, line := range lines {
		fields := strings.Split(line, "\t")
		require.Len(t, fields, 4, line)
		expr, modes := fields[0], "|"+fields[3]+"|"

		for _, ctx := range []Context{P2WSH, P2TR} {
			want, invalid := fields[1], "|P2WSH_INVALID|"
			if ctx == P2TR {
				invalid = "|TAPSCRIPT_INVALID|"
				if fields[2] != "=" {
					want = fields[2]
				}
			}
			if !strings.Contains(modes, "|VALID|") ||
				strings.Contains(modes, invalid) {

				continue
			}

			// Core's keys are compressed, and stand for their
			// x-only form in Tapscript.
			lookupVar := func(identifier string) ([]byte, error) {
				if !hexKey.MatchString(identifier) {
					return nil, nil
				}
				key, err := hex.DecodeString(identifier)
				if err != nil || ctx != P2TR {
					return key, err
				}

				return key[1:], nil
			}
			byHash := make(map[string][]byte)
			for _, id := range hexKey.FindAllString(expr, -1) {
				key, err := lookupVar(id)
				require.NoError(t, err)
				byHash[string(address.Hash160(key))] = key
			}
			keys := KeySource{
				LookupPubKey: func(hash []byte) ([]byte, bool) {
					key, ok := byHash[string(hash)]
					return key, ok
				},
			}

			// ApplyVars refuses the one test that repeats a key in
			// two multi, whose script Core gives.
			parsed, err := ParseInsane(expr, ctx)
			require.NoError(t, err, expr)
			if err := parsed.ApplyVars(lookupVar); err != nil {
				script, err := hex.DecodeString(want)
				require.NoError(t, err, expr)
				_, err = Decode(script, ctx, keys)
				require.ErrorContains(
					t, err, "duplicate key", expr,
				)
				node, err := DecodeInsane(script, ctx, keys)
				require.NoError(t, err, expr)
				decodedScript, err := node.Script()
				require.NoError(t, err, expr)
				require.Equal(t, script, decodedScript, expr)
				decoded++

				continue
			}

			script, err := parsed.Script()
			require.NoError(t, err, expr)
			if want != "?" {
				require.Equal(
					t, want, hex.EncodeToString(script),
					expr,
				)
			}

			node, err := DecodeInsane(script, ctx, keys)
			require.NoError(t, err, expr)
			decodedScript, err := node.Script()
			require.NoError(t, err, expr)
			require.Equal(t, script, decodedScript, expr)

			_, parseErr := Parse(expr, ctx)
			_, decodeErr := Decode(script, ctx, keys)
			require.Equal(
				t, parseErr == nil, decodeErr == nil,
				"%s: Parse says %v, Decode says %v", expr,
				parseErr, decodeErr,
			)
			decoded++
		}
	}
	require.NotZero(t, decoded)
}

// TestDecodeRustCases decodes the scripts of rust-miniscript's own decoding
// test, deserialize in src/miniscript/mod.rs at 698b97f, most of which its
// fuzzer found. rust decodes them with decode_consensus, which skips the
// sanity checks, as DecodeInsane does.
func TestDecodeRustCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		script string
		ok     bool
	}{
		{script: "", ok: false},
		{script: "00", ok: true},
		{script: "51", ok: true},
		{script: "69", ok: false},
		{script: "0000", ok: false},
		{script: "1001", ok: false},
		{script: "03990300b2", ok: false},
		{script: "8559b2", ok: false},
		{script: "4c0169b2", ok: false},
		{script: "0000af0000ae85", ok: false},
		{script: "0000000000af", ok: false},
		{script: "04009a2970af00", ok: false},
		{
			script: "2102ffffffffffffffefefefefefefefefefefef394c" +
				"0fe5b711179e124008584753ac6900",
			ok: false,
		},
	}
	for _, test := range tests {
		script, err := hex.DecodeString(test.script)
		require.NoError(t, err)

		_, err = DecodeInsane(script, P2WSH, KeySource{})
		require.Equal(
			t, test.ok, err == nil, "%q: %v", test.script, err,
		)
	}
}

// FuzzDecode decodes arbitrary bytes as a script in each context. Whatever
// decodes must have exactly the script it was decoded from, must parse back
// from its String into an expression with the same script, and must survive
// every other pass, and Decode must take the script exactly when Parse takes
// that expression.
func FuzzDecode(f *testing.F) {
	for _, ctx := range []Context{P2WSH, P2TR} {
		for i, vector := range readScriptVectors(f, ctx) {
			// A sample of the corpora keeps the seed run of every
			// go test short; TestDecodeCorpus decodes all of it.
			if i%20 != 0 {
				continue
			}
			script, err := hex.DecodeString(vector.scriptHex)
			require.NoError(f, err)
			f.Add(script)
		}
	}
	f.Add([]byte{})
	f.Add([]byte{txscript.OP_1})

	// Keys are named by their hex, which ApplyVars reads back.
	keys := make(map[Context]KeySource, 3)
	for _, ctx := range []Context{P2WSH, P2TR, Legacy} {
		keys[ctx] = KeySource{
			LookupPubKey: corpusKeySource(ctx).LookupPubKey,
		}
	}
	noVars := func(string) ([]byte, error) {
		return nil, nil
	}

	f.Fuzz(func(t *testing.T, script []byte) {
		if len(script) > maxTapscriptSize {
			return
		}

		for _, ctx := range []Context{P2WSH, P2TR, Legacy} {
			node, err := DecodeInsane(script, ctx, keys[ctx])
			if err != nil {
				continue
			}

			decodedScript, err := node.Script()
			require.NoError(t, err)
			require.Equal(t, script, decodedScript)

			reparsed, err := ParseInsane(node.String(), ctx)
			require.NoError(t, err, node.String())
			require.Equal(t, node.String(), reparsed.String())

			_, parseErr := Parse(node.String(), ctx)
			_, decodeErr := Decode(script, ctx, keys[ctx])
			require.Equal(
				t, parseErr == nil, decodeErr == nil,
				"%s: Parse says %v, Decode says %v",
				node.String(), parseErr, decodeErr,
			)

			// ApplyVars refuses a repeated key, which DecodeInsane
			// takes.
			if reparsed.ApplyVars(noVars) == nil {
				reparsedScript, err := reparsed.Script()
				require.NoError(t, err, node.String())
				require.Equal(t, script, reparsedScript)
			}

			exerciseAST(t, node.Clone(), ctx, node.String())
		}
	})
}

// BenchmarkDecode reports the time to decode a script of the rust-miniscript
// corpora, cycling through all of them.
func BenchmarkDecode(b *testing.B) {
	for _, ctx := range []Context{P2WSH, P2TR} {
		var scripts [][]byte
		for _, vector := range readScriptVectors(b, ctx) {
			script, err := hex.DecodeString(vector.scriptHex)
			require.NoError(b, err)
			scripts = append(scripts, script)
		}
		keys := corpusKeySource(ctx)

		b.Run(ctx.String(), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				script := scripts[i%len(scripts)]
				_, err := DecodeInsane(script, ctx, keys)
				if err != nil {
					require.FailNow(b, err.Error())
				}
			}
		})
	}
}
