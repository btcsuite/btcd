package miniscript

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	// Hashes of the right sizes for the policies of the tests.
	testHash32 = "926a54995ca48600920a19bf7bc502ca5f2f7d07e6f804c4f00ebf" +
		"0325084dbc"
	testHash20 = "6ad07d21fd5dfc646f0b30577045ce201616b9ba"
)

// policyString writes a policy in the notation parsePolicy reads, with the
// weights of every or, the way rust-miniscript writes it.
func policyString(p *concretePolicy) string {
	subs := make([]string, len(p.subs))
	for i, sub := range p.subs {
		subs[i] = policyString(sub)
		if p.fragment == policyOr {
			subs[i] = fmt.Sprintf("%d@%s", p.weights[i], subs[i])
		}
	}

	switch p.fragment {
	case policyAnd, policyOr:
		return p.fragment + "(" + strings.Join(subs, ",") + ")"

	case f_thresh:
		return fmt.Sprintf(
			"thresh(%d,%s)", p.k, strings.Join(subs, ","),
		)

	case f_older, f_after:
		return fmt.Sprintf("%s(%d)", p.fragment, p.leaf.args[0].num)

	default:
		return p.fragment + "(" + p.leaf.args[0].identifier + ")"
	}
}

// TestParsePolicy checks what parsePolicy makes of every fragment of the
// notation.
func TestParsePolicy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		policy string

		// want is the policy written back, if not as it was given.
		want string
	}{
		{policy: "pk(A)"},
		{policy: "after(1)"},
		{policy: "after(2147483647)"},
		{policy: "older(1)"},
		{policy: "older(2147483647)"},
		{policy: "sha256(" + testHash32 + ")"},
		{policy: "hash256(" + testHash32 + ")"},
		{policy: "ripemd160(" + testHash20 + ")"},
		{policy: "hash160(" + testHash20 + ")"},
		{policy: "and(pk(A),pk(B))"},
		{policy: "or(1@pk(A),1@pk(B))"},
		{policy: "thresh(2,pk(A),pk(B),pk(C))"},
		{policy: "thresh(1,pk(A))"},
		{
			policy: "or(99@pk(A),1@and(pk(B),older(144)))",
		},

		// A branch of an or has a weight of 1 unless it is given one.
		{
			policy: "or(pk(A),pk(B))",
			want:   "or(1@pk(A),1@pk(B))",
		},
		{
			policy: "or(pk(A),7@pk(B))",
			want:   "or(1@pk(A),7@pk(B))",
		},
		{policy: "or(4294967295@pk(A),4294967295@pk(B))"},
		{
			policy: "or(3@or(2@pk(A),pk(B)),and(pk(C),pk(D)))",
			want:   "or(3@or(2@pk(A),1@pk(B)),1@and(pk(C),pk(D)))",
		},
		{policy: "thresh(2,or(5@pk(A),1@pk(B)),pk(C),older(9))"},

		// Numbers are read the way Parse reads them, leading zeros
		// included.
		{policy: "older(007)", want: "older(7)"},
		{
			policy: "thresh(02,pk(A),pk(B),pk(C))",
			want:   "thresh(2,pk(A),pk(B),pk(C))",
		},
		{policy: "or(010@pk(A),pk(B))", want: "or(10@pk(A),1@pk(B))"},

		// Keys and hashes are identifiers, which nothing looks into,
		// and an @ in one is not a weight.
		{policy: "pk(@0/**)"},
		{policy: "or(2@pk(@0/**),1@pk(@1/**))"},
		{policy: "pk([d34db33f/48h/0h/0h/2h]xpub6ERApfZ/0/*)"},
		{policy: "sha256(H)"},
		{policy: "and(pk(key_1),sha256(H))"},
	}
	for _, test := range tests {
		p, err := parsePolicy(test.policy, P2WSH)
		require.NoError(t, err, test.policy)

		want := test.want
		if want == "" {
			want = test.policy
		}
		require.Equal(t, want, policyString(p), test.policy)

		// What is written back reads as the same policy.
		again, err := parsePolicy(want, P2WSH)
		require.NoError(t, err, want)
		require.Equal(t, want, policyString(again), test.policy)
	}

	// The fields the compiler reads.
	p, err := parsePolicy(
		"or(9@thresh(2,pk(A),pk(B),older(5)),pk(C))", P2TR,
	)
	require.NoError(t, err)
	require.Equal(t, policyOr, p.fragment)
	require.Equal(t, [2]uint64{9, 1}, p.weights)
	require.Nil(t, p.leaf)
	require.Len(t, p.subs, 2)

	thresh := p.subs[0]
	require.Equal(t, f_thresh, thresh.fragment)
	require.Equal(t, 2, thresh.k)
	require.Len(t, thresh.subs, 3)
	require.Equal(t, [2]uint64{}, thresh.weights)

	// A leaf is the miniscript fragment, in the context of the policy.
	older := thresh.subs[2]
	require.Equal(t, f_older, older.fragment)
	require.Empty(t, older.subs)
	require.Equal(t, f_older, older.leaf.identifier)
	require.Equal(t, P2TR, older.leaf.ctx)
	require.EqualValues(t, 5, older.leaf.args[0].num)
	require.True(t, older.leaf.timelock.csvWithHeight)

	require.Equal(t, "C", p.subs[1].leaf.args[0].identifier)
	require.Equal(t, []string{"A", "B", "C"}, p.keys(nil))
}

// TestParsePolicyErrors checks that parsePolicy refuses what is not a policy.
func TestParsePolicyErrors(t *testing.T) {
	t.Parallel()

	const (
		unknown = "unrecognized policy fragment: "
		noWraps = " must not have wrappers"
		weight  = "the weight of a branch of an or must be"
	)

	tests := []struct {
		policy string
		err    string
	}{
		// The notation itself, which createAST reads.
		{"", "unbalanced"},
		{"pk(A", "unbalanced"},
		{"pk(A))", "unbalanced"},
		{"pk(A),pk(B)", "unbalanced"},
		{"pk()", "the sequence () is invalid"},
		{"and(pk(A),,pk(B))", "the sequence ,, is invalid"},
		{"pk(A)pk(B)", "the sequence )pk is invalid"},
		{"(pk(A))", "invalid first or last character"},

		// Fragments that are not policy fragments, the miniscript
		// ones among them.
		{"PK(A)", unknown + "PK"},
		{" pk(A)", unknown + " pk"},
		{"and(pk(A), pk(B))", unknown + " pk"},
		{"A", unknown + "A"},
		{"pkh(A)", unknown + "pkh"},
		{"pk_k(A)", unknown + "pk_k"},
		{"and_v(pk(A),pk(B))", unknown + "and_v"},
		{"or_b(pk(A),pk(B))", unknown + "or_b"},
		{"multi(1,A,B)", unknown + "multi"},
		{"and(pk(A),0)", unknown + "0"},
		{"and(pk(A),1)", unknown + "1"},
		{"UNSATISFIABLE", unknown + "UNSATISFIABLE"},
		{"TRIVIAL", unknown + "TRIVIAL"},
		{"and(pk(A),TRIVIAL)", unknown + "TRIVIAL"},

		// A policy has no wrappers.
		{"v:pk(A)", "policy fragment pk" + noWraps},
		{"and(pk(A),s:pk(B))", "policy fragment pk" + noWraps},
		{"or(2@v:pk(A),pk(B))", "policy fragment pk" + noWraps},
		{"a:and(pk(A),pk(B))", "policy fragment and" + noWraps},

		// The arguments of the leaves, which argCheck reads.
		{"pk", "pk expects 1 arguments, got 0"},
		{"pk(A,B)", "pk expects 1 arguments, got 2"},
		{"pk(pk(A))", "argument of pk must not contain subexpressions"},
		{"pk(a:b)", "must not have wrappers"},
		{"sha256", "sha256 expects 1 arguments, got 0"},
		{"hash160(H,H)", "hash160 expects 1 arguments, got 2"},
		{"older", "older expects 1 arguments, got 0"},
		{"older(1,2)", "older expects 1 arguments, got 2"},
		{"older(0)", "older(n) -> n must 1 ≤ n < 2^31"},
		{"older(2147483648)", "older(n) -> n must 1 ≤ n < 2^31"},
		{"older(-1)", "older(k) => k must be an unsigned integer"},
		{"older(+1)", "older(k) => k must be an unsigned integer"},
		{"older(1.5)", "older(k) => k must be an unsigned integer"},
		{"older(x)", "older(k) => k must be an unsigned integer"},
		{"older(older(1))", "must not contain subexpressions"},
		{"after(0)", "after(n) -> n must 1 ≤ n < 2^31"},
		{"after(2147483648)", "after(n) -> n must 1 ≤ n < 2^31"},
		{"after(4294967296)", "after(n) -> n must 1 ≤ n < 2^31"},

		// and and or take two sub policies.
		{"and", "and expects 2 arguments, got 0"},
		{"and(pk(A))", "and expects 2 arguments, got 1"},
		{"and(pk(A),pk(B),pk(C))", "and expects 2 arguments, got 3"},
		{"or", "or expects 2 arguments, got 0"},
		{"or(pk(A))", "or expects 2 arguments, got 1"},
		{"or(pk(A),pk(B),pk(C))", "or expects 2 arguments, got 3"},
		{"and(pk(A),B)", unknown + "B"},
		{"or(pk(A),older(0))", "older(n) -> n must 1 ≤ n < 2^31"},

		// thresh takes a threshold and at least one sub policy.
		{"thresh", "thresh must have at least two arguments"},
		{"thresh(1)", "thresh must have at least two arguments"},
		{"thresh(0,pk(A),pk(B))", "thresh(k) -> k must 1 ≤ k ≤ n"},
		{"thresh(3,pk(A),pk(B))", "thresh(k) -> k must 1 ≤ k ≤ n"},
		{"thresh(k,pk(A),pk(B))", "thresh(k, ...) => k must be an"},
		{"thresh(pk(A),pk(B))", "must not contain subexpressions"},
		{"thresh(1,pk(A),B)", unknown + "B"},
		{"thresh(1,pk(A),2@pk(B))", unknown + "2@pk"},

		// A weight is a positive 32-bit integer before a branch of an
		// or.
		{"or(0@pk(A),pk(B))", weight},
		{"or(pk(A),0@pk(B))", weight},
		{"or(-1@pk(A),pk(B))", weight},
		{"or(1.5@pk(A),pk(B))", weight},
		{"or(x@pk(A),pk(B))", weight},
		{"or(@pk(A),pk(B))", weight},
		{"or(4294967296@pk(A),pk(B))", weight},
		{"or(1@2@pk(A),pk(B))", unknown + "2@pk"},
		{"or(1@,pk(B))", unknown},
		{"2@pk(A)", unknown + "2@pk"},
		{"and(2@pk(A),pk(B))", unknown + "2@pk"},
		{"or(pk(A),and(2@pk(B),pk(C)))", unknown + "2@pk"},
	}
	for _, test := range tests {
		_, err := parsePolicy(test.policy, P2WSH)
		require.ErrorContains(t, err, test.err, test.policy)
	}

	// A policy nests as deep as an expression does.
	nested := func(depth int) string {
		return strings.Repeat("and(pk(K),", depth-1) + "pk(K)" +
			strings.Repeat(")", depth-1)
	}
	_, err := parsePolicy(nested(maxNestingDepth), P2WSH)
	require.NoError(t, err)
	_, err = parsePolicy(nested(maxNestingDepth+1), P2WSH)
	require.ErrorContains(t, err, "more than the maximum nesting depth")

	// A weight is not a level of its own.
	weighted := func(depth int) string {
		return strings.Repeat("and(pk(K),", depth-2) +
			"or(1@pk(K),9@pk(K))" + strings.Repeat(")", depth-2)
	}
	p, err := parsePolicy(weighted(maxNestingDepth), P2WSH)
	require.NoError(t, err)
	for range maxNestingDepth - 2 {
		p = p.subs[1]
	}
	require.Equal(t, [2]uint64{1, 9}, p.weights)
	_, err = parsePolicy(weighted(maxNestingDepth+1), P2WSH)
	require.ErrorContains(t, err, "more than the maximum nesting depth")
}

// TestPolicyCheck checks the policies that are refused before the search:
// repeated keys, mixed time locks, and the two rules that rust-miniscript's
// is_safe_nonmalleable derives.
func TestPolicyCheck(t *testing.T) {
	t.Parallel()

	const (
		unsafe    = "policy can be satisfied without a signature"
		malleable = "policy has no miniscript that is not malleable"
		mixed     = "combination of height-based and time-based"
	)
	sha := "sha256(" + testHash32 + ")"

	tests := []struct {
		policy string

		// err is the error of the check, or empty if the policy
		// passes.
		err string
	}{
		{"pk(A)", ""},
		{"and(pk(A),pk(B))", ""},
		{"or(pk(A),pk(B))", ""},
		{"thresh(2,pk(A),pk(B),pk(C))", ""},

		// A key may only be used once, wherever it is.
		{"and(pk(A),pk(A))", "duplicate key A"},
		{"or(pk(A),and(pk(B),pk(A)))", "duplicate key A"},
		{"thresh(2,pk(A),pk(B),pk(B))", "duplicate key B"},
		{
			"or(pk(A),thresh(1,pk(C),and(older(1),pk(C))))",
			"duplicate key C",
		},
		{"and(pk(A),pk(a))", ""},

		// A lock in blocks and one in seconds on the same path. Two
		// of the same unit, or two of different units that no path
		// needs together, are fine.
		{"and(pk(A),and(after(1),after(500000000)))", mixed},
		{"and(pk(A),and(older(1),older(4194305)))", mixed},
		{"thresh(2,pk(A),after(1),after(500000000))", mixed},
		{"and(pk(A),thresh(2,older(1),older(4194305),pk(B)))", mixed},
		{"and(pk(A),and(after(499999999),after(1)))", ""},
		{"and(pk(A),and(after(500000000),after(1700000000)))", ""},
		{"and(pk(A),and(older(65535),older(1)))", ""},
		{"and(pk(A),and(older(4194305),older(4259839)))", ""},
		{"and(pk(A),and(after(1),older(4194305)))", ""},
		{"and(pk(A),or(after(1),after(500000000)))", malleable},
		{"or(and(pk(A),after(1)),and(pk(B),after(500000000)))", ""},
		{"thresh(1,and(pk(A),older(1)),and(pk(B),older(4194305)))", ""},

		// A leaf that is not a key needs no signature.
		{"after(1)", unsafe},
		{"older(1)", unsafe},
		{sha, unsafe},
		{"hash256(" + testHash32 + ")", unsafe},
		{"ripemd160(" + testHash20 + ")", unsafe},
		{"hash160(" + testHash20 + ")", unsafe},

		// An and needs a signature if either side does, and an or if
		// both do.
		{"and(pk(A),older(1))", ""},
		{"and(older(1),pk(A))", ""},
		{"and(older(1)," + sha + ")", unsafe},
		{"or(pk(A),older(1))", unsafe},
		{"or(older(1),pk(A))", unsafe},
		{"or(and(pk(A),older(1)),pk(B))", ""},
		{"or(and(pk(A),older(1))," + sha + ")", unsafe},

		// An or of two sides without a signature is malleable, even
		// under a key.
		{"and(pk(A),or(older(1),after(1)))", malleable},
		{"and(pk(A),or(" + sha + ",older(1)))", malleable},
		{"and(pk(A),or(pk(B),older(1)))", ""},
		{"and(pk(A),and(older(1)," + sha + "))", ""},

		// A thresh needs a signature if fewer than k of its sub
		// policies do without one, and is malleable if more than k
		// do.
		{"thresh(2,pk(A),pk(B),older(1))", ""},
		{"thresh(2,pk(A),older(1),after(1))", unsafe},
		{"thresh(1,pk(A),pk(B),older(1))", unsafe},
		{"thresh(3,pk(A),older(1),after(1))", ""},
		{"and(pk(Z),thresh(2,pk(A),older(1),after(1)))", ""},
		{"and(pk(Z),thresh(1,pk(A),older(1),after(1)))", malleable},
		{"and(pk(Z),thresh(1,pk(A),pk(B),older(1)))", ""},
		{
			"and(pk(Z),thresh(2,older(1),after(1)," + sha + "))",
			malleable,
		},
		{"and(pk(Z),thresh(3,older(1),after(1)," + sha + "))", ""},

		// A sub policy that is malleable makes the policy malleable.
		{"and(pk(Z),and(pk(A),or(older(1),after(1))))", malleable},
		{"and(pk(Z),or(pk(A),or(older(1),after(1))))", malleable},
		{
			"and(pk(Z),thresh(2,pk(A),pk(B)," +
				"or(older(1),after(1))))",
			malleable,
		},
	}
	for _, test := range tests {
		p, err := parsePolicy(test.policy, P2WSH)
		require.NoError(t, err, test.policy)

		err = p.check()
		if test.err == "" {
			require.NoError(t, err, test.policy)
			continue
		}
		require.ErrorContains(t, err, test.err, test.policy)
	}
}
