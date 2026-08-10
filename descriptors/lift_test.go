package descriptors

import (
	"encoding/json"
	"testing"

	"github.com/btcsuite/btcd/descriptors/miniscript"
	"github.com/stretchr/testify/require"
)

// TestSemanticPolicyString checks the canonical rendering of a semantic policy:
// keys as pk(...), locktimes and hashes by their named forms, k=n thresholds as
// and(...), k=1 thresholds as or(...), and other thresholds as thresh(k, ...).
func TestSemanticPolicyString(t *testing.T) {
	t.Parallel()

	key := func(k string) *SemanticPolicy {
		return &SemanticPolicy{Type: SemanticPolicyTypeKey, Key: &k}
	}
	after := func(v uint32) *SemanticPolicy {
		return &SemanticPolicy{
			Type:     SemanticPolicyTypeAfter,
			LockTime: &v,
		}
	}
	older := func(v uint32) *SemanticPolicy {
		return &SemanticPolicy{
			Type:     SemanticPolicyTypeOlder,
			LockTime: &v,
		}
	}
	sha := func(h string) *SemanticPolicy {
		return &SemanticPolicy{Type: SemanticPolicyTypeSha256, Hash: &h}
	}
	thresh := func(k uint, subs ...*SemanticPolicy) *SemanticPolicy {
		return &SemanticPolicy{
			Type:      SemanticPolicyTypeThresh,
			Threshold: &k,
			Policies:  subs,
		}
	}

	tests := []struct {
		name   string
		policy *SemanticPolicy
		want   string
	}{{
		name:   "unsatisfiable",
		policy: &SemanticPolicy{Type: SemanticPolicyTypeUnsatisfiable},
		want:   "UNSATISFIABLE",
	}, {
		name:   "trivial",
		policy: &SemanticPolicy{Type: SemanticPolicyTypeTrivial},
		want:   "TRIVIAL",
	}, {
		name:   "key",
		policy: key("A"),
		want:   "pk(A)",
	}, {
		name:   "after",
		policy: after(100),
		want:   "after(100)",
	}, {
		name:   "older",
		policy: older(65535),
		want:   "older(65535)",
	}, {
		name:   "sha256",
		policy: sha("deadbeef"),
		want:   "sha256(deadbeef)",
	}, {
		name:   "and is a k=n threshold",
		policy: thresh(2, key("A"), key("B")),
		want:   "and(pk(A),pk(B))",
	}, {
		name:   "or is a k=1 threshold",
		policy: thresh(1, key("A"), key("B")),
		want:   "or(pk(A),pk(B))",
	}, {
		name:   "general threshold",
		policy: thresh(2, key("A"), key("B"), key("C")),
		want:   "thresh(2,pk(A),pk(B),pk(C))",
	}, {
		name:   "nested",
		policy: thresh(1, key("A"), thresh(2, key("B"), older(144))),
		want:   "or(pk(A),and(pk(B),older(144)))",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tc.want, tc.policy.String())
		})
	}
}

// TestFromMiniscriptPolicy checks the conversion from a miniscript semantic
// policy to the descriptor-level SemanticPolicy: keys, hex-encoded hashes and
// locktimes are carried through, and thresholds recurse while keeping their
// threshold value.
func TestFromMiniscriptPolicy(t *testing.T) {
	t.Parallel()

	// A key maps to a key policy.
	got := fromMiniscriptPolicy(&miniscript.Policy{
		Type: miniscript.PolicyKey,
		Key:  "A",
	})
	require.Equal(t, SemanticPolicyTypeKey, got.Type)
	require.Equal(t, "A", *got.Key)

	// A hash is hex-encoded.
	got = fromMiniscriptPolicy(&miniscript.Policy{
		Type: miniscript.PolicySha256,
		Hash: []byte{0xde, 0xad},
	})
	require.Equal(t, SemanticPolicyTypeSha256, got.Type)
	require.Equal(t, "dead", *got.Hash)

	// A locktime is carried through.
	got = fromMiniscriptPolicy(&miniscript.Policy{
		Type:     miniscript.PolicyOlder,
		Locktime: 144,
	})
	require.Equal(t, SemanticPolicyTypeOlder, got.Type)
	require.Equal(t, uint32(144), *got.LockTime)

	// Trivial and unsatisfiable map across unchanged.
	require.Equal(
		t, SemanticPolicyTypeTrivial,
		fromMiniscriptPolicy(
			&miniscript.Policy{Type: miniscript.PolicyTrivial},
		).Type,
	)
	require.Equal(
		t, SemanticPolicyTypeUnsatisfiable,
		fromMiniscriptPolicy(
			&miniscript.Policy{
				Type: miniscript.PolicyUnsatisfiable,
			},
		).Type,
	)

	// A threshold recurses into its sub policies and keeps its threshold.
	got = fromMiniscriptPolicy(&miniscript.Policy{
		Type: miniscript.PolicyThresh,
		K:    1,
		Subs: []*miniscript.Policy{
			{Type: miniscript.PolicyKey, Key: "A"},
			{Type: miniscript.PolicyOlder, Locktime: 144},
		},
	})
	require.Equal(t, uint(1), *got.Threshold)
	require.Len(t, got.Policies, 2)
	require.Equal(t, "or(pk(A),older(144))", got.String())
}

// TestSemanticPolicyStringIncomplete checks that a policy which is not the
// output of Lift renders the optional fields it left unset as a placeholder
// instead of panicking. The type is exported with JSON tags, so a consumer can
// unmarshal a document that omits them.
func TestSemanticPolicyStringIncomplete(t *testing.T) {
	t.Parallel()

	// A nil policy, including one nested in a threshold, is a valid
	// receiver.
	var nilPolicy *SemanticPolicy
	require.Equal(t, "<missing>", nilPolicy.String())

	for _, tc := range []struct {
		name string
		json string
		want string
	}{{
		name: "key without key",
		json: `{"type":"key"}`,
		want: "pk(<missing>)",
	}, {
		name: "after without locktime",
		json: `{"type":"after"}`,
		want: "after(<missing>)",
	}, {
		name: "older without locktime",
		json: `{"type":"older"}`,
		want: "older(<missing>)",
	}, {
		name: "sha256 without hash",
		json: `{"type":"sha256"}`,
		want: "sha256(<missing>)",
	}, {
		name: "hash160 without hash",
		json: `{"type":"hash160"}`,
		want: "hash160(<missing>)",
	}, {
		name: "thresh without threshold",
		json: `{"type":"thresh","policies":[{"type":"trivial"},` +
			`{"type":"key","key":"A"}]}`,
		want: "thresh(<missing>,TRIVIAL,pk(A))",
	}, {
		name: "thresh with a nil sub policy",
		json: `{"type":"thresh","threshold":1,"policies":[null,null]}`,
		want: "or(<missing>,<missing>)",
	}, {
		name: "unknown type",
		json: `{"type":"nonsense"}`,
		want: "<unknown>",
	}} {

		t.Run(tc.name, func(t *testing.T) {
			var p SemanticPolicy
			require.NoError(t, json.Unmarshal([]byte(tc.json), &p))
			require.Equal(t, tc.want, p.String())
		})
	}
}

// TestLiftHashCommitments checks that lifting a parsed descriptor preserves
// literal hash commitments without first deriving its keys or compiling it.
func TestLiftHashCommitments(t *testing.T) {
	t.Parallel()

	// Hash commitments are already concrete in a descriptor, unlike keys
	// with wildcards. Lifting must preserve them even before ApplyVars
	// runs.
	for _, fragment := range []struct {
		name string
		hash string
	}{
		{"sha256", testSha256},
		{"hash256", testSha256},
		{"ripemd160", testHash160},
		{"hash160", testHash160},
	} {

		t.Run(fragment.name, func(t *testing.T) {
			hash := fragment.name + "(" + fragment.hash + ")"
			d, err := NewDescriptor(
				"wsh(and_v(v:pk(" + basicTestXpub +
					")," + hash + "))",
			)
			require.NoError(t, err)

			policy, err := d.Lift()
			require.NoError(t, err)
			require.Equal(
				t, "and(pk("+basicTestXpub+"),"+hash+")",
				policy.String(),
			)
		})
	}
}

// TestLiftMultisigAndAfter checks the lift of a bare multisig, of a k-of-n
// multisig with 1 < k < n, and of an absolute time lock.
func TestLiftMultisigAndAfter(t *testing.T) {
	t.Parallel()

	a, b, c := genCompressed, bipKeyCompressed, secretTwoKey
	tests := []struct {
		desc string
		want string
	}{{
		desc: "multi(1," + a + "," + b + ")",
		want: "or(pk(" + a + "),pk(" + b + "))",
	}, {
		desc: "wsh(multi(2," + a + "," + b + "," + c + "))",
		want: "thresh(2,pk(" + a + "),pk(" + b + "),pk(" + c + "))",
	}, {
		desc: "wsh(and_v(v:pk(" + a + "),after(100)))",
		want: "and(pk(" + a + "),after(100))",
	}}

	for _, tc := range tests {
		d, err := NewDescriptor(tc.desc)
		require.NoError(t, err)

		policy, err := d.Lift()
		require.NoError(t, err)
		require.Equal(t, tc.want, policy.String(), tc.desc)
	}
}

// TestLiftPrivateKeys checks that a lifted policy names the public keys of a
// descriptor with private ones, in every position a key is lifted from.
func TestLiftPrivateKeys(t *testing.T) {
	t.Parallel()

	leaf := "and(pk(" + testXpub + "/1h/*),older(144))"
	for _, tc := range []struct {
		desc string
		want string
	}{{
		desc: "wpkh(" + testXprv + "/1h/*)",
		want: "pk(" + testXpub + "/1h/*)",
	}, {
		desc: "sh(multi(1," + testWIF + "," + testXprv + "))",
		want: "or(pk(" + bipKeyCompressed + "),pk(" + testXpub + "))",
	}, {
		desc: "wsh(and_v(v:pk(" + testXprv + "/1h/*),older(144)))",
		want: leaf,
	}, {
		desc: "tr(" + testWIF + ",and_v(v:pk(" + testXprv +
			"/1h/*),older(144)))",
		want: "or(pk(" + bipKeyCompressed[2:] + ")," + leaf + ")",
	}} {
		d, err := NewDescriptor(tc.desc)
		require.NoError(t, err)

		policy, err := d.Lift()
		require.NoError(t, err)
		require.Equal(t, tc.want, policy.String(), tc.desc)
	}
}

// TestLiftSymbolicHash checks that a descriptor with a hash that is only a name
// does not lift, as opposed to a miniscript, whose hashes may still be supplied.
func TestLiftSymbolicHash(t *testing.T) {
	t.Parallel()

	for _, desc := range []string{
		"wsh(and_v(v:pk(" + genCompressed + "),sha256(H)))",
		"tr(" + genXOnly + ",and_v(v:pk(" + secretTwoXOnly +
			"),sha256(H)))",
	} {
		d, err := NewDescriptor(desc)
		require.NoError(t, err)

		_, err = d.Lift()
		require.ErrorContains(t, err, "unresolved hash", desc)
	}
}
