package descriptors

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// loadCorpus reads the descriptor corpus test vector file, returning every
// non-empty, non-comment line as a descriptor string.
func loadCorpus(tb testing.TB) []string {
	tb.Helper()

	file, err := os.Open(filepath.Join(
		"testdata", "descriptors_corpus.txt",
	))
	require.NoError(tb, err, "open corpus")
	defer func() {
		require.NoError(tb, file.Close())
	}()

	var descs []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		descs = append(descs, line)
	}
	require.NoError(tb, scanner.Err(), "scan corpus")

	return descs
}

// networkParams maps a test-vector network name to its chaincfg parameters.
// The two reference implementations spell the names differently, and
// rust-bitcoin shortened its own spelling along the way, so every name a vector
// file carries is accepted here.
func networkParams(t *testing.T, network string) *chaincfg.Params {
	t.Helper()

	switch network {
	case "mainnet", "main":
		return &chaincfg.MainNetParams

	case "testnet", "test":
		return &chaincfg.TestNet3Params

	case "regtest":
		return &chaincfg.RegressionNetParams

	default:
		require.FailNowf(t, "unknown network", "network: %s", network)
		return nil
	}
}

// testAddress is an address derivation and its expected result or error.
type testAddress struct {
	Network         string `json:"network"`
	MultipathIndex  uint32 `json:"multipathIndex"`
	DerivationIndex uint32 `json:"derivationIndex"`
	Address         string `json:"address"`
	ExpectErr       string `json:"expectErr"`
}

// derivationTestVector checks parsing, checksum display and address derivation.
type derivationTestVector struct {
	Name         string         `json:"name"`
	Descriptor   string         `json:"descriptor"`
	HasChecksum  bool           `json:"hasChecksum"`
	Checksum     string         `json:"checksum"`
	NumMultipath uint32         `json:"numMultipath"`
	ExpectErr    string         `json:"expectErr"`
	Addresses    []*testAddress `json:"addresses"`
}

// TestDerivationVectors runs the derivation test vectors copied from the
// descriptors-go reference implementation.
func TestDerivationVectors(t *testing.T) {
	t.Parallel()

	file, err := os.Open(filepath.Join("testdata", "derivation.json"))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, file.Close())
	}()

	var vectors []*derivationTestVector
	require.NoError(t, json.NewDecoder(file).Decode(&vectors))

	for _, vector := range vectors {
		t.Run(vector.Name, func(t *testing.T) {
			t.Parallel()

			descriptor, err := NewDescriptor(vector.Descriptor)
			if vector.ExpectErr != "" {
				require.ErrorContains(t, err, vector.ExpectErr)
				return
			}
			require.NoError(t, err)

			require.EqualValues(
				t, vector.NumMultipath,
				descriptor.MultipathLen(),
			)

			expected := vector.Descriptor
			if !vector.HasChecksum {
				expected += vector.Checksum
			}
			require.Equal(t, expected, descriptor.String())

			for _, addr := range vector.Addresses {
				params := networkParams(t, addr.Network)
				got, err := descriptor.AddressAt(
					params, addr.MultipathIndex,
					addr.DerivationIndex,
				)
				if addr.ExpectErr != "" {
					require.ErrorContains(
						t, err, addr.ExpectErr,
					)
					continue
				}

				require.NoError(t, err)
				require.Equal(t, addr.Address, got)
			}
		})
	}
}

// TestSplitArgs checks that a comma-separated argument list is split only at
// the top nesting level, respecting (), {}, [] and <> grouping.
func TestSplitArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want []string
	}{{
		name: "flat list",
		in:   "a,b,c",
		want: []string{"a", "b", "c"},
	}, {
		name: "nested parens",
		in:   "a,f(b,c),d",
		want: []string{"a", "f(b,c)", "d"},
	}, {
		name: "nested braces",
		in:   "a,{b,c},d",
		want: []string{"a", "{b,c}", "d"},
	}, {
		name: "multipath angle brackets",
		in:   "a,<0;1>,b",
		want: []string{"a", "<0;1>", "b"},
	}, {
		name: "single element",
		in:   "a",
		want: []string{"a"},
	}, {
		name: "empty string",
		in:   "",
		want: []string{""},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tc.want, splitArgs(tc.in))
		})
	}
}

// TestSplitFunc checks that a "name(inner)" expression is split into its name
// and inner content, and that inputs without that shape are rejected.
func TestSplitFunc(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		in        string
		wantName  string
		wantInner string
		wantOK    bool
	}{{
		name:      "single arg",
		in:        "wpkh(inner)",
		wantName:  "wpkh",
		wantInner: "inner",
		wantOK:    true,
	}, {
		name:      "multiple args",
		in:        "tr(a,b)",
		wantName:  "tr",
		wantInner: "a,b",
		wantOK:    true,
	}, {
		name:      "empty inner",
		in:        "pk()",
		wantName:  "pk",
		wantInner: "",
		wantOK:    true,
	}, {
		name:   "no parentheses",
		in:     "0",
		wantOK: false,
	}, {
		name:   "no name",
		in:     "()",
		wantOK: false,
	}, {
		name:   "unterminated",
		in:     "wpkh(inner",
		wantOK: false,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			name, inner, ok := splitFunc(tc.in)
			require.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				require.Equal(t, tc.wantName, name)
				require.Equal(t, tc.wantInner, inner)
			}
		})
	}
}

// TestStripChecksum checks that a valid "#checksum" suffix is accepted and
// stripped, a missing suffix is passed through, and a wrong checksum is
// rejected.
func TestStripChecksum(t *testing.T) {
	t.Parallel()

	body := "wpkh(" + basicTestXpub + "/*)"
	withChecksum := body + "#" + descriptorChecksum(body)

	got, err := stripChecksum(withChecksum)
	require.NoError(t, err)
	require.Equal(t, body, got)

	got, err = stripChecksum(body)
	require.NoError(t, err)
	require.Equal(t, body, got)

	_, err = stripChecksum(body + "#deadbeef")
	require.Error(t, err)
}

// TestForEachLeaf checks that a taproot script tree is walked left to right,
// with the correct per-leaf depth, that a single leaf has depth zero, and that
// an error from the callback stops the walk.
func TestForEachLeaf(t *testing.T) {
	t.Parallel()

	leaf := func(name string) *node {
		return &node{kind: nodeMs, msExpr: name}
	}

	// tr(key, {A, {B, C}}): A is at depth 1, B and C at depth 2.
	tree := &tapTree{
		left: &tapTree{leaf: leaf("A")},
		right: &tapTree{
			left:  &tapTree{leaf: leaf("B")},
			right: &tapTree{leaf: leaf("C")},
		},
	}

	type visit struct {
		expr  string
		depth int
	}
	collect := func(tt *tapTree) []visit {
		var visits []visit
		err := tt.forEachLeaf(0, func(l *node, depth int) error {
			visits = append(visits, visit{l.msExpr, depth})
			return nil
		})
		require.NoError(t, err)
		return visits
	}

	require.Equal(t, []visit{{"A", 1}, {"B", 2}, {"C", 2}}, collect(tree))

	// A single leaf is at depth zero.
	require.Equal(t, []visit{{"A", 0}}, collect(&tapTree{leaf: leaf("A")}))

	// An error from the callback halts the walk and propagates.
	sentinel := errors.New("stop")
	err := tree.forEachLeaf(0, func(*node, int) error {
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
}

// TestNewDescriptorRejectsInsaneMiniscript checks that the miniscript sanity
// checks reach the descriptor layer: descriptors whose script is provably
// unspendable, malleable by third parties, over a consensus limit or broken by
// mixed time locks used to be accepted here and produced a perfectly
// ordinary-looking address.
func TestNewDescriptorRejectsInsaneMiniscript(t *testing.T) {
	t.Parallel()

	const (
		key1 = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f" +
			"2815b16f81798"
		key2 = "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7aba" +
			"c09b95c709ee5"
		xOnly1 = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f" +
			"2815b16f81798"
		xOnly2 = "c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7aba" +
			"c09b95c709ee5"
	)

	tests := []struct {
		name   string
		desc   string
		errStr string
	}{{
		// A type-V witness script cannot leave a true value on the
		// stack, so coins sent to this address are unspendable.
		name:   "unspendable wsh",
		desc:   "wsh(v:pk(" + key1 + "))",
		errStr: "type B, but is type V",
	}, {
		name:   "malleable wsh",
		desc:   "wsh(or_b(pk(" + key1 + "),al:pk(" + key2 + ")))",
		errStr: "malleable",
	}, {
		name: "timelock mixing wsh",
		desc: "wsh(and_v(v:pk(" + key1 + "),and_v(v:older(10)," +
			"older(4194305))))",
		errStr: "combination of height-based and time-based",
	}, {
		// Anyone can spend this tapscript leaf once the time lock
		// expires.
		name:   "tapscript leaf without signature",
		desc:   "tr(" + xOnly1 + ",older(144))",
		errStr: "does not need signature",
	}, {
		name: "malleable tapscript leaf",
		desc: "tr(" + xOnly1 + ",or_b(pk(" + xOnly2 + "),al:pk(" +
			xOnly1 + ")))",
		errStr: "malleable",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := NewDescriptor(tc.desc)
			require.ErrorContains(t, err, tc.errStr)
		})
	}
}

// TestDuplicateDerivedKeys checks that a miniscript is rejected at parse time
// if two of its keys are the same public key written differently, as Core does.
// Such a descriptor used to parse, and then failed to derive any address. The
// keys are compared as Core's KeyCompare does: derived at child 0 of the first
// multipath path, or as written if they cannot be derived there.
func TestDuplicateDerivedKeys(t *testing.T) {
	t.Parallel()

	const (
		// key is the public key of wif, the key pair of the BIP381
		// and BIP383 test vectors.
		key = "03a34b99f22c790c4e36b2b3c2c35a36db06226e41c692fc82b8b5" +
			"6ac1c540c5bd"
		wif = "L4rK1yDtCWekvXuE6oXD9jCYfFNV2cWRpVuPLBcCU2z8TrisoyY1"

		// xpub is the extended key of the BIP387 test vectors.
		xpub = "xpub6ERApfZwUNrhLCkDtcHTcxd75RbzS1ed54G1LkBUHQVHQKqhM" +
			"khgbmJbZRkrgZw4koxb5JaHWkY4ALHY2grBGRjaDMzQLcgJvLJuZ" +
			"ZvRcEL"

		// xpub derives xpubChild0 at 0/0 and xpubChild1 at 0/1.
		xpubChild0 = "038145454b87fc9ec3557478d6eadc2aea290b50f3c469" +
			"b828abeb542ae8f8849d"
		xpubChild1 = "02377ad06450813b5f7e10bc94b8b662513398c2d83086" +
			"f8e67349a00909a5a5a4"
	)
	andV := func(a, b string) string {
		return "and_v(v:pk(" + a + "),pk(" + b + "))"
	}

	for _, desc := range []string{
		"wsh(" + andV(wif, key) + ")",
		"wsh(" + andV("[deadbeef/1]"+key, key) + ")",
		"wsh(" + andV(xpub+"/0/*", "[01020304/5]"+xpub+"/0/*") + ")",
		"wsh(" + andV(xpub+"/<0;1>/*", xpub+"/0/*") + ")",
		"sh(" + andV(wif, key) + ")",

		// In a tap leaf the x-only and the compressed form of a key
		// are the same key in the script.
		"tr(" + key + "," + andV(key[2:], key) + ")",

		// Keys are compared at child 0, where xpub/0/* derives
		// xpubChild0, as in Core.
		"wsh(" + andV(xpub+"/0/*", xpubChild0) + ")",
	} {

		_, err := NewDescriptor(desc)
		require.ErrorContainsf(
			t, err, "duplicate key", "descriptor %s", desc,
		)
	}

	// Only the first multipath path is compared, as in Core, so a
	// descriptor whose keys only collide on a later path parses, and
	// that path is where it fails.
	desc, err := NewDescriptor(
		"wsh(" + andV(xpub+"/<0;1>/*", xpub+"/<2;1>/*") + ")",
	)
	require.NoError(t, err)
	_, err = desc.AddressAt(&chaincfg.MainNetParams, 0, 0)
	require.NoError(t, err)
	_, err = desc.AddressAt(&chaincfg.MainNetParams, 1, 0)
	require.ErrorContains(t, err, "duplicate key")

	// No other child is compared, so a key that xpub/0/* only derives at
	// child 1 parses, as in Core.
	_, err = NewDescriptor("wsh(" + andV(xpub+"/0/*", xpubChild1) + ")")
	require.NoError(t, err)

	// A hardened step below an xpub cannot be derived, so such keys are
	// compared as written, and two different spellings are not taken for
	// the same key.
	_, err = NewDescriptor(
		"wsh(" + andV(xpub+"/0h/*", "[01020304/5]"+xpub+"/0h/*") + ")",
	)
	require.NoError(t, err)

	// A tr() leaf that is a single multi_a may repeat a key, as in Core.
	_, err = NewDescriptor(
		"tr(" + key + ",multi_a(1," + key[2:] + "," + key + "))",
	)
	require.NoError(t, err)
}
