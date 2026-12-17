package miniscript

import (
	"bufio"
	"os"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/stretchr/testify/require"
)

// TestString checks that String writes every form of syntactic sugar the way
// Core's ToString does, whichever form the expression was parsed from.
func TestString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		expr string
		ctx  Context
		want string
	}{
		{expr: "0", want: "0"},
		{expr: "1", want: "1"},
		{expr: "pk_k(A)", want: "pk_k(A)"},
		{expr: "pk_h(A)", want: "pk_h(A)"},
		{expr: "c:pk_k(A)", want: "pk(A)"},
		{expr: "pk(A)", want: "pk(A)"},
		{expr: "c:pk_h(A)", want: "pkh(A)"},
		{expr: "pkh(A)", want: "pkh(A)"},
		{expr: "vc:pk_k(A)", want: "v:pk(A)"},
		{expr: "and_v(v:pk(A),1)", want: "tv:pk(A)"},
		{expr: "tv:pk(A)", want: "tv:pk(A)"},
		{expr: "a:and_v(v:pk(A),1)", want: "atv:pk(A)"},
		{expr: "or_i(0,pk(A))", want: "l:pk(A)"},
		{expr: "or_i(pk(A),0)", want: "u:pk(A)"},
		{expr: "or_i(0,or_i(pk(A),0))", want: "lu:pk(A)"},
		{expr: "or_i(0,0)", want: "l:0"},
		{expr: "or_i(pk(A),pk(B))", want: "or_i(pk(A),pk(B))"},
		{expr: "andor(pk(A),pk(B),0)", want: "and_n(pk(A),pk(B))"},
		{expr: "and_n(pk(A),pk(B))", want: "and_n(pk(A),pk(B))"},
		{
			expr: "andor(pk(A),pk(B),pk(C))",
			want: "andor(pk(A),pk(B),pk(C))",
		},
		{
			expr: "c:and_v(v:pk(A),pk_k(B))",
			want: "c:and_v(v:pk(A),pk_k(B))",
		},
		{
			expr: "and_b(pk(A),ac:or_i(pk_k(B),pk_h(C)))",
			want: "and_b(pk(A),ac:or_i(pk_k(B),pk_h(C)))",
		},
		{
			// d: is only u, as thresh needs, in Tapscript.
			expr: "thresh(2,pk(A),sc:pk_k(B),sdv:older(144))",
			ctx:  P2TR,
			want: "thresh(2,pk(A),s:pk(B),sdv:older(144))",
		},
		{expr: "j:pk(A)", want: "j:pk(A)"},
		{expr: "n:pk(A)", want: "n:pk(A)"},

		// Numbers are written in decimal whatever their spelling.
		{expr: "older(0144)", want: "older(144)"},
		{expr: "after(0500000000)", want: "after(500000000)"},
		{expr: "multi(02,A,B,C)", want: "multi(2,A,B,C)"},
		{expr: "multi_a(01,A,B)", ctx: P2TR, want: "multi_a(1,A,B)"},
		{
			expr: "thresh(02,pk(A),s:pk(B))",
			want: "thresh(2,pk(A),s:pk(B))",
		},

		// Keys and hashes keep their identifiers.
		{expr: "sha256(H)", want: "sha256(H)"},
		{
			expr: "hash160(ABCDEF0123456789ABCDEF0123456789" +
				"ABCDEF01)",
			want: "hash160(ABCDEF0123456789ABCDEF0123456789" +
				"ABCDEF01)",
		},
		{expr: "multi_a(1,A,B)", ctx: P2TR, want: "multi_a(1,A,B)"},
		{
			expr: "sortedmulti_a(1,B,A)",
			ctx:  P2TR,
			want: "sortedmulti_a(1,B,A)",
		},
	}
	for _, test := range tests {
		node, err := ParseInsane(test.expr, test.ctx)
		require.NoError(t, err, test.expr)
		require.Equal(t, test.want, node.String(), test.expr)
	}
}

// TestStringRoundTrip parses every expression of the rust-miniscript corpora,
// writes it with String and parses the result again. The two trees must be
// the same and compile to the same script, and the second must write the same
// string.
func TestStringRoundTrip(t *testing.T) {
	t.Parallel()

	for _, ctx := range []Context{P2WSH, P2TR} {
		lookupVar := corpusKeyLookup(ctx)
		for _, vector := range readScriptVectors(t, ctx) {
			node, err := ParseInsane(vector.expr, ctx)
			require.NoError(t, err, vector.expr)

			str := node.String()
			reparsed, err := ParseInsane(str, ctx)
			require.NoError(
				t, err, "%s written as %s", vector.expr, str,
			)
			require.Equal(t, str, reparsed.String(), vector.expr)
			require.Equal(t, node, reparsed, vector.expr)

			// An expression with a repeated key compiles to no
			// script at all, see runScriptDifferential.
			if node.ApplyVars(lookupVar) != nil {
				continue
			}
			require.NoError(t, reparsed.ApplyVars(lookupVar), str)

			script, err := node.Script()
			require.NoError(t, err, vector.expr)
			reparsedScript, err := reparsed.Script()
			require.NoError(t, err, str)
			require.Equal(t, script, reparsedScript, vector.expr)
		}
	}
}

// scriptVector is a row of the rust-miniscript script corpora, an expression
// and the hex of the script rust-miniscript builds for it.
type scriptVector struct {
	expr      string
	scriptHex string
}

// readScriptVectors returns the rows of the rust-miniscript script corpus of
// the given context, leaving out the expressions rust-miniscript rejects.
func readScriptVectors(t *testing.T, ctx Context) []scriptVector {
	t.Helper()

	path := "testdata/scripts_from_rust.tsv"
	if ctx == P2TR {
		path = "testdata/scripts_from_rust_tap.tsv"
	}

	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, f.Close())
	}()

	var vectors []scriptVector
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		expr, scriptHex, found := strings.Cut(scanner.Text(), "\t")
		require.True(t, found, scanner.Text())
		if scriptHex == "ERR" {
			continue
		}
		vectors = append(vectors, scriptVector{
			expr:      expr,
			scriptHex: scriptHex,
		})
	}
	require.NoError(t, scanner.Err())
	require.NotEmpty(t, vectors)

	return vectors
}

// corpusKeys returns the keys A to Z of the rust-miniscript corpora in the
// given context. Each is the compressed or x-only public key of the secret
// key whose only nonzero byte is the letter's 1-based index.
func corpusKeys(ctx Context) map[string][]byte {
	keys := make(map[string][]byte, 26)
	for i := 1; i <= 26; i++ {
		var secret [32]byte
		secret[31] = byte(i)
		_, pub := btcec.PrivKeyFromBytes(secret[:])

		key := pub.SerializeCompressed()
		if ctx == P2TR {
			key = schnorr.SerializePubKey(pub)
		}
		keys[string(rune('A'+i-1))] = key
	}

	return keys
}

// corpusKeyLookup returns an ApplyVars callback that resolves the keys of the
// rust-miniscript corpora and leaves every other identifier to be decoded as
// hex.
func corpusKeyLookup(ctx Context) func(string) ([]byte, error) {
	keys := corpusKeys(ctx)
	return func(identifier string) ([]byte, error) {
		return keys[identifier], nil
	}
}
