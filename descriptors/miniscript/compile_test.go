package miniscript

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// errNoMiniscript is what the error of a policy that the compiler finds no
// miniscript for starts with.
const errNoMiniscript = "the compiler found no miniscript for the policy " +
	"that fits the "

// keyPolicies writes pk(K<i>) for n keys numbered from first, with commas
// between them.
func keyPolicies(first, n int) string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("pk(K%d)", first+i)
	}

	return strings.Join(keys, ",")
}

// keyHashes writes the sub expressions of a thresh of n key hashes numbered
// from first: pkh(K<first>) and then a:pkh(K<i>) for the others, with commas
// between them.
func keyHashes(first, n int) string {
	subs := make([]string, n)
	for i := range subs {
		subs[i] = fmt.Sprintf("a:pkh(K%d)", first+i)
	}
	subs[0] = strings.TrimPrefix(subs[0], "a:")

	return strings.Join(subs, ",")
}

// liftPolicy returns the abstract policy of a concrete one, the way
// rust-miniscript lifts it: an and is a threshold of all of its sub policies
// and an or a threshold of one.
func liftPolicy(t *testing.T, p *concretePolicy) *Policy {
	t.Helper()

	subs := make([]*Policy, len(p.subs))
	for i, sub := range p.subs {
		subs[i] = liftPolicy(t, sub)
	}
	// A hash that is not written as hex keeps its identifier, as in Lift.
	hash := func(kind PolicyType) *Policy {
		identifier := p.leaf.args[0].identifier
		value, err := hex.DecodeString(identifier)
		if err != nil {
			return &Policy{Type: kind, HashID: identifier}
		}

		return &Policy{Type: kind, Hash: value}
	}

	switch p.fragment {
	case f_pk:
		return &Policy{Type: PolicyKey, Key: p.leaf.args[0].identifier}

	case f_after:
		return &Policy{
			Type:     PolicyAfter,
			Locktime: uint32(p.leaf.args[0].num),
		}

	case f_older:
		return &Policy{
			Type:     PolicyOlder,
			Locktime: uint32(p.leaf.args[0].num),
		}

	case f_sha256:
		return hash(PolicySha256)

	case f_hash256:
		return hash(PolicyHash256)

	case f_ripemd160:
		return hash(PolicyRipemd160)

	case f_hash160:
		return hash(PolicyHash160)

	case policyAnd:
		return &Policy{Type: PolicyThresh, K: len(subs), Subs: subs}

	case policyOr:
		return &Policy{Type: PolicyThresh, K: 1, Subs: subs}

	case f_thresh:
		return &Policy{Type: PolicyThresh, K: p.k, Subs: subs}

	default:
		require.FailNow(t, "unexpected policy fragment", p.fragment)
		return nil
	}
}

// sortedPolicy writes a normalized abstract policy with the sub policies of
// every threshold in a fixed order, so that two policies that only differ in
// the order of their sub policies are written the same.
func sortedPolicy(p *Policy) string {
	switch p.Type {
	case PolicyUnsatisfiable:
		return "UNSATISFIABLE"

	case PolicyTrivial:
		return "TRIVIAL"

	case PolicyKey:
		return "pk(" + p.Key + ")"

	case PolicyAfter:
		return fmt.Sprintf("after(%d)", p.Locktime)

	case PolicyOlder:
		return fmt.Sprintf("older(%d)", p.Locktime)

	case PolicyThresh:
		subs := make([]string, len(p.Subs))
		for i, sub := range p.Subs {
			subs[i] = sortedPolicy(sub)
		}
		slices.Sort(subs)

		return fmt.Sprintf(
			"thresh(%d,%s)", p.K, strings.Join(subs, ","),
		)

	default:
		if p.HashID != "" {
			return fmt.Sprintf("hash%d(%s)", p.Type, p.HashID)
		}

		return fmt.Sprintf("hash%d(%x)", p.Type, p.Hash)
	}
}

// requireCompiles compiles a policy and checks what holds of every result: it
// is the tree Parse makes of the expression it is written as, which makes it
// sane, and it lifts to the policy it was compiled from.
func requireCompiles(t *testing.T, policy string, ctx Context) *AST {
	t.Helper()

	node, err := CompilePolicy(policy, ctx)
	require.NoError(t, err, policy)

	parsed, err := Parse(node.String(), ctx)
	require.NoError(t, err, policy)
	require.Equal(t, parsed, node, policy)

	p, err := parsePolicy(policy, ctx)
	require.NoError(t, err, policy)
	lifted, err := node.Lift()
	require.NoError(t, err, policy)
	require.Equal(
		t, sortedPolicy(liftPolicy(t, p).Normalize()),
		sortedPolicy(lifted), policy,
	)

	return node
}

// TestCompilePolicy checks the expression CompilePolicy returns for a policy
// in each script context. The expressions in P2WSH and P2TR are the ones
// rust-miniscript at 698b97f returns.
func TestCompilePolicy(t *testing.T) {
	t.Parallel()

	const (
		sha     = "sha256(" + testHash32 + ")"
		hash160 = "hash160(" + testHash20 + ")"

		// none is the expression of a policy the compiler finds no
		// miniscript for in a context.
		none = "-"
	)

	tests := []struct {
		policy string

		// want is the expression in P2WSH, tr the one in P2TR if it
		// is not the same, and legacy the one in Legacy if it is not
		// the same.
		want, tr, legacy string
	}{
		// The policies of the tests of rust-miniscript's compiler
		// (compile_basic, compile_timelocks, compile_q, compile_misc,
		// compile_thresh, compile_tr_thresh and
		// compile_and_n_dissat_cost in src/policy/compiler.rs).
		{policy: "pk(A)", want: "pk(A)"},
		{policy: "and(pk(A),pk(B))", want: "and_v(v:pk(A),pk(B))"},
		{policy: "or(pk(A),pk(B))", want: "or_b(pk(A),s:pk(B))"},
		{
			policy: "thresh(2,pk(A),pk(B),pk(C))",
			want:   "multi(2,A,B,C)",
			tr:     "multi_a(2,A,B,C)",
		},
		{
			policy: "or(thresh(1,pk(A),pk(B)),pk(C))",
			want:   "t:or_c(pk(C),v:multi(1,A,B))",
			tr:     "t:or_c(pk(C),v:multi_a(1,A,B))",
		},
		{
			policy: "and(pk(A),or(and(after(9),pk(B))," +
				"and(after(1000000000),pk(C))))",
			want: "and_v(v:pk(A),andor(pk(B),after(9)," +
				"and_v(v:pk(C),after(1000000000))))",
		},
		{
			policy: "or(1@and(pk(A),pk(B)),127@pk(C))",
			want:   "or_d(pk(C),and_v(v:pkh(A),pkh(B)))",
		},

		// Its "CSV reordering trick" and its Liquid policy.
		{
			policy: "and(older(10000),thresh(2," +
				keyPolicies(5, 3) + "))",
			want: "and_v(v:multi(2,K5,K6,K7),older(10000))",
			tr:   "and_v(v:multi_a(2,K5,K6,K7),older(10000))",
		},
		{
			policy: "or(127@thresh(3," + keyPolicies(0, 5) + ")," +
				"1@and(older(10000),thresh(2," +
				keyPolicies(5, 3) + ")))",
			want: "or_d(multi(3,K0,K1,K2,K3,K4),and_v(v:thresh(2," +
				"pkh(K5),a:pkh(K6),a:pkh(K7)),older(10000)))",
			tr: "or_d(multi_a(3,K0,K1,K2,K3,K4),and_v(v:thresh(2," +
				"pkh(K5),a:pkh(K6),a:pkh(K7)),older(10000)))",
		},

		// A threshold of keys is the multisig of the context, unless
		// it needs all of them. That one is their and, as in
		// rust-miniscript, though from five keys on a multi would
		// cost less in P2WSH and Legacy.
		{
			policy: "thresh(1," + keyPolicies(0, 4) + ")",
			want:   "multi(1,K0,K1,K2,K3)",
			tr:     "multi_a(1,K0,K1,K2,K3)",
		},
		{
			policy: "thresh(3," + keyPolicies(0, 4) + ")",
			want:   "multi(3,K0,K1,K2,K3)",
			tr:     "multi_a(3,K0,K1,K2,K3)",
		},
		{
			policy: "thresh(3,pk(B),pk(C),pk(D))",
			want:   "and_v(v:and_v(v:pk(B),pk(C)),pk(D))",
		},
		{policy: "thresh(1,pk(A))", want: "pk(A)"},
		{policy: "thresh(2,pk(A),pk(B))", want: "and_v(v:pk(A),pk(B))"},
		{
			policy: "thresh(2,pk(A),older(10))",
			want:   "and_v(v:pk(A),older(10))",
		},

		// The policy rust-miniscript's concrete policy tests parse, a
		// federation of 14 with an emergency 2-of-3 after 4096
		// blocks. Its script does not fit a P2SH redeem script.
		{
			policy: "or(and(older(4096),thresh(2,pk(A),pk(B)," +
				"pk(C))),thresh(11," + keyPolicies(1, 14) +
				"))",
			want: "andor(multi(2,A,B,C),older(4096),multi(11,K1," +
				"K2,K3,K4,K5,K6,K7,K8,K9,K10,K11,K12,K13,K14))",
			tr: "andor(multi_a(2,A,B,C),older(4096),multi_a(11," +
				"K1,K2,K3,K4,K5,K6,K7,K8,K9,K10,K11,K12,K13," +
				"K14))",
			legacy: none,
		},

		// The examples of the policy compiler at
		// https://bitcoin.sipa.be/miniscript, whose H stands for a
		// hash: a single key, one of two keys, a user with a 2FA
		// service that expires, a 3-of-3 that turns into a 2-of-3,
		// and the three BOLT #3 policies.
		{policy: "pk(key_1)", want: "pk(key_1)"},
		{
			policy: "or(pk(key_1),pk(key_2))",
			want:   "or_b(pk(key_1),s:pk(key_2))",
		},
		{
			policy: "or(99@pk(key_likely),pk(key_unlikely))",
			want:   "t:or_c(pk(key_likely),v:pkh(key_unlikely))",
		},
		{
			policy: "and(pk(key_user),or(99@pk(key_service)," +
				"older(12960)))",
			want: "and_v(or_c(pk(key_service),v:older(12960))," +
				"pk(key_user))",
		},
		{
			policy: "thresh(3,pk(key_1),pk(key_2),pk(key_3)," +
				"older(12960))",
			want: "thresh(3,pk(key_1),s:pk(key_2),s:pk(key_3)," +
				"snl:older(12960))",
			legacy: none,
		},
		{
			policy: "or(pk(key_revocation),and(pk(key_local)," +
				"older(1008)))",
			want: "or_d(pk(key_revocation),and_v(v:pk(key_local)," +
				"older(1008)))",
		},
		{
			policy: "or(pk(key_revocation),and(pk(key_remote)," +
				"or(pk(key_local)," + hash160 + ")))",
			want: "or_d(pk(key_revocation),and_v(" +
				"v:pk(key_remote),or_i(pkh(key_local)," +
				hash160 + ")))",
			tr: "t:or_c(pk(key_revocation),and_v(" +
				"v:pk(key_remote),or_c(pk(key_local),v:" +
				hash160 + ")))",
			legacy: "t:or_c(pk(key_revocation),and_v(" +
				"v:pk(key_remote),or_c(pk(key_local),v:" +
				hash160 + ")))",
		},
		{
			policy: "or(pk(key_revocation),and(pk(key_remote)," +
				"or(and(pk(key_local)," + hash160 + ")," +
				"older(1008))))",
			want: "or_d(pk(key_revocation),and_v(" +
				"v:pk(key_remote),or_i(and_v(" +
				"v:pkh(key_local)," + hash160 +
				"),older(1008))))",
			legacy: "or_d(pk(key_revocation),and_v(" +
				"v:pk(key_remote),andor(pk(key_local)," +
				hash160 + ",older(1008))))",
		},

		// A weight moves the likely branch to where it is cheap to
		// satisfy, and the unlikely one behind a key hash.
		{
			policy: "or(99@pk(A),1@and(pk(B),older(144)))",
			want:   "or_d(pk(A),and_v(v:pkh(B),older(144)))",
		},
		{
			policy: "or(1@pk(A),99@pk(B))",
			want:   "t:or_c(pk(B),v:pkh(A))",
		},
		{
			policy: "or(pk(A),and(pk(B),older(144)))",
			want:   "or_d(pk(A),and_v(v:pk(B),older(144)))",
		},

		// An or of two ands is an andor, and one under a c: wrapper
		// if both end in a key.
		{
			policy: "or(and(pk(A)," + sha + ")," +
				"and(pk(B),older(10)))",
			want: "andor(pk(A)," + sha + ",and_v(v:pk(B)," +
				"older(10)))",
		},
		{
			policy: "or(and(pk(A),pk(B)),and(pk(C),pk(D)))",
			want:   "c:andor(pk(A),pk_k(B),and_v(v:pk(C),pk_k(D)))",
		},
		{
			policy: "and(or(pk(A),pk(B)),or(pk(C),pk(D)))",
			want: "and_v(or_c(pk(A),v:pk(B))," +
				"or_b(pk(C),s:pk(D)))",
		},

		// Legacy has no or_i, so there the compiler has to pick
		// another or.
		{
			policy: "or(pk(A),or(pk(B),pk(C)))",
			want:   "t:or_c(pk(A),vc:or_i(pk_h(B),pk_h(C)))",
			legacy: "t:or_c(pk(A),or_c(pk(B),v:pkh(C)))",
		},

		// A sub policy of a thresh has to be dissatisfiable, which
		// takes a j: for a hash and an l: for a time lock. Legacy has
		// neither l: nor d: to make a time lock dissatisfiable.
		{
			policy: "thresh(2,pk(A),pk(B)," + sha + ")",
			want:   "thresh(2,pk(A),s:pk(B),sjtv:" + sha + ")",
		},
		{
			policy: "thresh(1,pk(A),and(pk(B),older(10)))",
			want:   "thresh(1,pk(A),snj:and_v(v:pk(B),older(10)))",
		},
		{
			policy: "thresh(2,pk(A),pk(B),older(10))",
			want:   "thresh(2,pk(A),s:pk(B),snl:older(10))",
			legacy: none,
		},
		{
			policy: "and(pk(A),thresh(2,older(10)," + sha +
				",pk(B)))",
			want: "and_v(v:pk(A),thresh(2,jtv:" + sha + "," +
				"snl:older(10),s:pk(B)))",
			legacy: none,
		},

		// An and that has to be dissatisfiable can be an and_n, which
		// is andor(X,Y,0). The first policy is the one of
		// rust-miniscript's compile_and_n_dissat_cost test.
		{
			policy: "thresh(4,and(or(1@pk(A),1@pk(B))," + sha +
				"),pk(C),pk(D),pk(E),pk(F))",
			want: "thresh(4,and_n(or_b(pk(A),s:pk(B))," + sha +
				"),s:pk(C),s:pk(D),s:pk(E),s:pk(F))",
		},
		{
			policy: "thresh(2,and(pk(A),pk(B)),and(or(pk(C)," +
				"and(pk(D),pk(E))),or(2@pk(F)," +
				"99@older(65535))),pk(G))",
			want: "thresh(2,and_b(pk(A),s:pk(B)),an:and_n(" +
				"c:andor(pk(D),pk_k(E),pk_k(C)),or_i(pkh(F)," +
				"older(65535))),s:pk(G))",
			legacy: "thresh(2,and_b(pk(A),s:pk(B)),an:and_n(" +
				"c:andor(pk(D),pk_k(E),pk_k(C)),or_d(" +
				"jtv:pkh(F),older(65535))),s:pk(G))",
		},

		// More keys than a multi takes, in the contexts that have
		// it, is a thresh of them.
		{
			policy: "thresh(2," + keyPolicies(0, 20) + ")",
			want: "multi(2,K0,K1,K2,K3,K4,K5,K6,K7,K8,K9,K10,K11," +
				"K12,K13,K14,K15,K16,K17,K18,K19)",
			tr: "multi_a(2,K0,K1,K2,K3,K4,K5,K6,K7,K8,K9,K10,K11," +
				"K12,K13,K14,K15,K16,K17,K18,K19)",
			legacy: none,
		},
		{
			policy: "thresh(15," + keyPolicies(0, 21) + ")",
			want: "thresh(15,pk(K0),s:pk(K1),s:pk(K2),s:pk(K3)," +
				"s:pk(K4),s:pk(K5),s:pk(K6),s:pk(K7)," +
				"s:pk(K8),s:pk(K9),s:pk(K10),s:pk(K11)," +
				"s:pk(K12),s:pk(K13),s:pk(K14),s:pk(K15)," +
				"s:pk(K16),s:pk(K17),s:pk(K18),s:pk(K19)," +
				"s:pk(K20))",
			tr: "multi_a(15,K0,K1,K2,K3,K4,K5,K6,K7,K8,K9,K10," +
				"K11,K12,K13,K14,K15,K16,K17,K18,K19,K20)",
			legacy: none,
		},

		// A set that expects a dissatisfaction gets the candidates of
		// the policy compiled to be never dissatisfied, wrapped, even
		// when none of the fragments the search builds for it fits.
		// Under the odds of the first branch the thresh is built from
		// sub expressions of 8 and 11 opcodes, and 21 of them need
		// more than 201. No expression of 21 keys fits Legacy.
		{
			policy: "or(9@pk(A),1@thresh(2," +
				keyPolicies(0, 21) + "))",
			want: "t:or_c(pk(A),v:thresh(2," +
				keyHashes(0, 21) + "))",
			legacy: none,
		},

		// The same, with the multi as the fragment that does not fit:
		// in Legacy its 16 keys take more than 520 bytes.
		{
			policy: "or(9@pk(A),1@thresh(2," +
				keyPolicies(0, 16) + "))",
			want: "t:or_c(pk(A),v:thresh(2," +
				keyHashes(0, 16) + "))",
		},

		// And with an and: under the odds of the second branch, every
		// and the search builds of the candidates of the two
		// thresholds goes over a limit of the context, P2WSH's for
		// the first policy and Legacy's for the second.
		{
			policy: "or(9@pk(Z),1@and(thresh(2," +
				keyPolicies(0, 12) + "," + sha + ")," +
				"thresh(2," + keyPolicies(12, 14) + "," +
				hash160 + ")))",
			want: "t:or_c(pk(Z),v:and_v(v:thresh(2," +
				keyHashes(0, 12) + ",sjtv:" + sha + ")," +
				"thresh(2," + keyHashes(12, 14) + ",sjtv:" +
				hash160 + ")))",
			tr: "or_d(pk(Z),and_v(v:thresh(2," +
				keyHashes(0, 12) + ",sjtv:" + sha + ")," +
				"thresh(2," + keyHashes(12, 14) + ",sjtv:" +
				hash160 + ")))",
			legacy: none,
		},
		{
			policy: "or(9@pk(Z),1@and(thresh(2," +
				keyPolicies(0, 6) + "," + sha + ")," +
				"thresh(2," + keyPolicies(6, 8) + "," +
				hash160 + ")))",
			want: "or_d(pk(Z),and_v(v:thresh(2," +
				keyHashes(0, 6) + ",sjtv:" + sha + ")," +
				"thresh(2," + keyHashes(6, 8) + ",sjtv:" +
				hash160 + ")))",
		},

		// A thresh counts as built only if its script fits the
		// context. In Legacy the one built under the odds of the
		// second branch takes more than 520 bytes, and with no
		// fragment built for that set the policy has no expression.
		{
			policy: "or(9@pk(Z),1@thresh(2," +
				keyPolicies(0, 15) + "," + sha + "))",
			want: "t:or_c(pk(Z),v:thresh(2," +
				keyHashes(0, 15) + ",sjtv:" + sha + "))",
			legacy: none,
		},

		// Tapscript has no such size, so there the thresh counts as
		// built even where its script takes more than the 10,000
		// bytes the package allows, as for 310 keys.
		{
			policy: "or(9@pk(Z),1@thresh(2," +
				keyPolicies(0, 310) + "," + sha + "))",
			want: none,
			tr: "t:or_c(pk(Z),v:thresh(2," +
				keyHashes(0, 310) + ",sjtv:" + sha + "))",
			legacy: none,
		},

		// The policies below tell apart choices of the search that
		// the ones above leave open. A branch that an or_d
		// dissatisfies is compiled for being dissatisfied as often as
		// the other branch is taken.
		{
			policy: "or(and(pk(A),after(1)),50@or(3@pk(B),pk(C)))",
			want: "or_d(or_d(pk(B),pkh(C)),and_v(v:pkh(A)," +
				"after(1)))",
			tr: "or_d(or_b(pk(B),s:pk(C)),and_v(v:pkh(A)," +
				"after(1)))",
		},

		// The Z of an andor is dissatisfied when the or it stands for
		// is, as a sub policy of a thresh can be.
		{
			policy: "thresh(3,or(pk(A),9@and(pk(B),after(1)))," +
				"older(1),after(1),pk(C))",
			want: "thresh(3,n:andor(pk(B),after(1),jtv:pkh(A))," +
				"snl:older(1),snl:after(1),s:pk(C))",
			legacy: none,
		},

		// So is a sub policy of a thresh when the thresh is, and a u:
		// around the time lock is cheaper to dissatisfy than an l:.
		{
			policy: "thresh(2,thresh(1,pk(A),after(1)),pk(B)," +
				"pk(C))",
			want: "thresh(2,ltv:thresh(1,pk(A),snu:after(1))," +
				"s:pk(B),s:pk(C))",
			legacy: none,
		},

		// Of two expressions that cost the same, the one the search
		// makes first stays. It makes an or_b before an or_d, and
		// goes through the candidates of the first sub policy one by
		// one against all those of the second.
		{
			policy: "thresh(2,after(1),pk(A),or(pk(B),thresh(2," +
				"pk(C),pk(D),pk(E))))",
			want: "thresh(2,or_b(multi(2,C,D,E),s:pk(B)),s:pk(A)," +
				"snl:after(1))",
			tr: "thresh(2,or_b(multi_a(2,C,D,E),s:pk(B)),s:pk(A)," +
				"snl:after(1))",
			legacy: none,
		},
		{
			policy: "and(pk(A),thresh(1,or(and(pk(B),older(1))," +
				hash160 + "),pk(C)))",
			want: "and_v(v:pk(A),thresh(1,n:or_i(and_v(v:pkh(B)," +
				"older(1)),jtv:" + hash160 + "),s:pk(C)))",
			legacy: "and_v(v:pk(A),thresh(1,n:andor(pk(B)," +
				"older(1),jtv:" + hash160 + "),s:pk(C)))",
		},

		// The sub policies of an and are compiled for the
		// dissatisfaction the and passes on to them: the or inside
		// the thresh gets a u:, where one that is rarely dissatisfied
		// would get an l:.
		{
			policy: "thresh(1,and(thresh(1,pk(A),or(pk(B)," +
				"pk(C))),pk(D)),pk(E))",
			want: "thresh(1,and_b(thresh(1,utvc:or_i(pk_h(B)," +
				"pk_h(C)),s:pk(A)),s:pk(D)),s:pk(E))",
			legacy: "thresh(1,and_b(thresh(1,or_b(jtv:pkh(B)," +
				"s:pk(C)),s:pk(A)),s:pk(D)),s:pk(E))",
		},
		{
			policy: "thresh(1,and(after(1),thresh(1,or(pk(A)," +
				"pk(B)),pk(C))),pk(D))",
			want: "thresh(1,n:and_n(thresh(1,utvc:or_i(pk_h(A)," +
				"pk_h(B)),s:pk(C)),after(1)),s:pk(D))",
			legacy: "thresh(1,n:and_n(thresh(1,or_b(jtv:pkh(A)," +
				"s:pk(B)),s:pk(C)),after(1)),s:pk(D))",
		},

		// The Y of an and_n only runs once its X is satisfied, so it
		// is compiled as never dissatisfied, which gives the time
		// lock an l:.
		{
			policy: "thresh(2,and(or(pk(A),pk(B)),thresh(1,pk(C)," +
				"older(1))),pk(D),pk(E))",
			want: "thresh(2,and_n(or_b(pk(A),s:pk(B)),thresh(1," +
				"pk(C),snl:older(1))),s:pk(D),s:pk(E))",
			legacy: none,
		},

		// The X of an andor is also dissatisfied when the or it stands
		// for is, as a sub policy of a thresh. Only Legacy, which has
		// no or_i, compiles this one to an andor.
		{
			policy: "thresh(1,or(9@pk(A),1000@and(" +
				"after(1700000000),or(pk(B),pk(C))))," +
				"pk(D),pk(E),thresh(2,pk(F),older(1)))",
			want: "thresh(1,utvc:or_i(pk_h(A),and_v(" +
				"v:after(1700000000),or_i(pk_h(B),pk_h(C))))," +
				"s:pk(D),s:pk(E),anj:and_v(v:pkh(F),older(1)))",
			tr: "thresh(1,utvc:or_i(pk_h(A),and_v(" +
				"v:after(1700000000),or_i(pk_h(B),pk_h(C))))," +
				"s:pk(D),s:pk(E),snj:and_v(v:pk(F),older(1)))",
			legacy: "thresh(1,n:andor(or_b(jtv:pkh(B),s:pk(C))," +
				"after(1700000000),jtv:pkh(A)),s:pk(D)," +
				"s:pk(E),anj:and_v(v:pkh(F),older(1)))",
		},

		// The X of an andor is dissatisfied when the other branch of
		// the or is taken.
		{
			policy: "and(or(older(1),and(thresh(1,pk(A),or(pk(B)," +
				"pk(C))),after(1))),pk(D))",
			want: "and_v(v:pk(D),andor(thresh(1,utvc:or_i(" +
				"pk_h(B),pk_h(C)),s:pk(A)),after(1),older(1)))",
			legacy: "and_v(v:pk(D),andor(thresh(1,or_b(" +
				"jtv:pkh(B),s:pk(C)),s:pk(A)),after(1)," +
				"older(1)))",
		},

		// The Z of an or_d is dissatisfied when the or is, which it
		// is here as the X of an or_c.
		{
			policy: "or(9@or(thresh(1,or(pk(A),pk(B)),pk(C))," +
				"2@pk(D)),pk(E))",
			want: "t:or_c(or_d(pk(D),thresh(1,utvc:or_i(pk_h(A)," +
				"pk_h(B)),s:pk(C))),v:pkh(E))",
			legacy: "t:or_c(or_d(pk(D),thresh(1,or_d(jtv:pkh(A)," +
				"jtv:pkh(B)),s:pk(C))),v:pkh(E))",
		},

		// Each side of an or_b is dissatisfied when the other side is
		// taken and when the or is dissatisfied. Only Legacy compiles
		// this policy to an or_b.
		{
			policy: "and(pk(A),or(9@after(1),or(pk(B),and(pk(C)," +
				"older(1)))))",
			want: "and_v(v:pk(A),or_i(or_i(pkh(B),and_v(v:pkh(C)," +
				"older(1))),after(1)))",
			legacy: "and_v(or_c(or_b(jtv:pkh(B),aj:and_v(" +
				"v:pkh(C),older(1))),v:after(1)),pk(A))",
		},

		// An and_b is built with its sub policies in both orders, and
		// here the cheapest has the second one first.
		{
			policy: "thresh(1,and(and(pk(A),pk(B)),older(144))," +
				"and(pk(C),thresh(1,pk(D),pk(E))))",
			want: "thresh(1,jc:and_v(v:older(144),and_v(v:pk(A)," +
				"pk_k(B))),a:and_b(multi(1,D,E),s:pk(C)))",
			tr: "thresh(1,jc:and_v(v:older(144),and_v(v:pk(A)," +
				"pk_k(B))),a:and_b(multi_a(1,D,E),s:pk(C)))",
		},
	}

	contexts := []Context{P2WSH, P2TR, Legacy}
	for _, test := range tests {
		wants := []string{test.want, test.tr, test.legacy}
		for i, ctx := range contexts {
			want := wants[i]
			if want == "" {
				want = test.want
			}
			if want == none {
				_, err := CompilePolicy(test.policy, ctx)
				require.ErrorContains(
					t, err, errNoMiniscript, test.policy,
				)
				continue
			}

			node := requireCompiles(t, test.policy, ctx)
			require.Equalf(t, want, node.String(), "%s in %v",
				test.policy, ctx)
		}
	}
}

// TestCompilePolicyScript checks the script of three policies whose script
// rust-miniscript gives: the HTLC of its examples/htlc.rs, and the single key
// and the "CSV reordering trick" of the compile_misc test of its compiler.
func TestCompilePolicyScript(t *testing.T) {
	t.Parallel()

	// An expression whose keys are hex needs no lookup.
	script := func(policy string) []byte {
		node := requireCompiles(t, policy, P2WSH)
		err := node.ApplyVars(func(string) ([]byte, error) {
			return nil, nil
		})
		require.NoError(t, err)

		script, err := node.Script()
		require.NoError(t, err)

		return script
	}

	const (
		redeem = "02222222222222222222222222222222222222222222222222" +
			"2222222222222222"
		refund = "02020202020202020202020202020202020202020202020202" +
			"0202020202020202"
		secret = "11111111111111111111111111111111111111111111111111" +
			"11111111111111"
	)
	htlc := "or(10@and(sha256(" + secret + "),pk(" + redeem + "))," +
		"1@and(older(4444),pk(" + refund + ")))"
	node := requireCompiles(t, htlc, P2WSH)
	require.Equal(
		t, "andor(pk("+redeem+"),sha256("+secret+"),"+
			"and_v(v:pkh("+refund+"),older(4444)))", node.String(),
	)
	require.Equal(
		t, "21"+redeem+"ac6476a91451814f108670aced2d77c1805ddd6634"+
			"bc9d473188ad025c11b26782012088a820"+secret+"8768",
		hex.EncodeToString(script(htlc)),
	)

	// The keys of rust-miniscript's test, whose secret keys are the
	// numbers from 1 in the first byte.
	keys := make([][]byte, 8)
	names := make([]string, len(keys))
	for i := range keys {
		secret := [32]byte{byte(i + 1)}
		_, pub := btcec.PrivKeyFromBytes(secret[:])
		keys[i] = pub.SerializeCompressed()
		names[i] = hex.EncodeToString(keys[i])
	}

	want, err := txscript.NewScriptBuilder().AddData(keys[0]).
		AddOp(txscript.OP_CHECKSIG).Script()
	require.NoError(t, err)
	require.Equal(t, want, script("pk("+names[0]+")"))

	want, err = txscript.NewScriptBuilder().AddOp(txscript.OP_2).
		AddData(keys[5]).AddData(keys[6]).AddData(keys[7]).
		AddOp(txscript.OP_3).AddOp(txscript.OP_CHECKMULTISIGVERIFY).
		AddInt64(10000).AddOp(txscript.OP_CHECKSEQUENCEVERIFY).Script()
	require.NoError(t, err)
	require.Equal(t, want, script(
		"and(older(10000),thresh(2,pk("+names[5]+"),pk("+names[6]+
			"),pk("+names[7]+")))",
	))
}

// TestCompilePolicyCost checks the cost the compiler gives the best expression
// of two policies against the numbers the compile_q test of rust-miniscript's
// compiler asserts, to the last bit. The second policy repeats keys, which
// that test also compiles without the checks of a policy.
func TestCompilePolicyCost(t *testing.T) {
	t.Parallel()

	const hash = "sha256(66687aadf862bd776c8fc18b8e9f8e20089714856ee233b3" +
		"902a591d0d5f2925)"

	tests := []struct {
		policy          string
		script, witness float64
	}{{
		policy:  "or(1@and(pk(A),pk(B)),127@pk(C))",
		script:  87,
		witness: 67.0390625,
	}, {
		policy: "and(and(and(or(127@thresh(2,pk(A),pk(B),thresh(2," +
			"or(127@pk(A),1@pk(B)),after(100),or(and(pk(C)," +
			"after(200)),and(pk(D)," + hash + ")),pk(E)))," +
			"1@pk(F))," + hash + "),or(127@pk(G),1@after(300)))," +
			"or(127@after(400),pk(H)))",
		script:  433,
		witness: 275.7909749348958,
	}}
	for _, test := range tests {
		p, err := parsePolicy(test.policy, P2TR)
		require.NoError(t, err)

		c := newCompiler(P2TR, maxCandidateSets)
		set, err := c.candidates(p, 1, optProb{})
		require.NoError(t, err)
		best, ok := set.best(func(cand candidate) bool {
			return cand.node.basicType == typeB
		})
		require.True(t, ok)

		require.EqualValues(t, test.script, best.node.scriptLen)
		require.Equal(t, test.witness, best.satCost)
		require.Equal(t, test.script+test.witness, best.cost)
	}
}

// TestCompilePolicyErrors checks the policies CompilePolicy refuses.
func TestCompilePolicyErrors(t *testing.T) {
	t.Parallel()

	const (
		sha       = "sha256(" + testHash32 + ")"
		unsafe    = "policy can be satisfied without a signature"
		malleable = "policy has no miniscript that is not malleable"
	)

	tests := []struct {
		policy string
		err    string
	}{
		// What is not a policy.
		{"", "unbalanced"},
		{"pk(A", "unbalanced"},
		{"pkh(A)", "unrecognized policy fragment: pkh"},
		{"and_v(v:pk(A),pk(B))", "unrecognized policy fragment: and_v"},
		{"v:pk(A)", "policy fragment pk must not have wrappers"},
		{"and(pk(A),pk(B),pk(C))", "and expects 2 arguments, got 3"},
		{"older(0)", "older(n) -> n must 1 ≤ n < 2^31"},
		{"or(0@pk(A),pk(B))", "the weight of a branch of an or must"},
		{"thresh(3,pk(A),pk(B))", "thresh(k) -> k must 1 ≤ k ≤ n"},

		// The policies rust-miniscript's compile_basic,
		// compile_timelocks and shared_limits tests expect an error
		// for.
		{"after(9)", unsafe},
		{"older(1)", unsafe},
		{sha, unsafe},
		{"thresh(2,after(9),after(9),pk(A))", unsafe},
		{"and(pk(A),or(after(9),after(9)))", malleable},
		{
			"and(pk(A),and(after(9),after(1000000000)))",
			"combination of height-based and time-based time locks",
		},
		{"or(pk(K),pk(K))", "duplicate key K"},

		// A policy can be safe and still be malleable.
		{"and(pk(A),or(" + sha + ",older(1)))", malleable},
		{"or(pk(A),older(1))", unsafe},
	}
	for _, test := range tests {
		for _, ctx := range []Context{P2WSH, P2TR, Legacy} {
			_, err := CompilePolicy(test.policy, ctx)
			require.ErrorContainsf(t, err, test.err, "%s in %v",
				test.policy, ctx)
		}
	}

	// A context that is none of the three has none of their limits in
	// Parse.
	for _, ctx := range []Context{Context(3), Context(255)} {
		_, err := CompilePolicy("pk(A)", ctx)
		require.ErrorContains(t, err, "unknown context", ctx)
	}
}

// TestCompilePolicyLimits checks policies whose cheapest expression is at a
// resource limit of the context, most of them from the segwit_limits and
// shared_limits tests of rust-miniscript's compiler.
func TestCompilePolicyLimits(t *testing.T) {
	t.Parallel()

	allOf := func(first, n int) string {
		return fmt.Sprintf("thresh(%d,%s)", n, keyPolicies(first, n))
	}

	tests := []struct {
		name   string
		policy string

		// ok tells whether the policy compiles in P2WSH, P2TR and
		// Legacy.
		ok [3]bool
	}{{
		// 100 signatures are 100 witness elements, the most a P2WSH
		// spend may have besides its script. rust-miniscript counts
		// the script as well and refuses this one.
		name:   "100 keys",
		policy: allOf(0, 100),
		ok:     [3]bool{true, true, false},
	}, {
		name:   "101 keys",
		policy: allOf(0, 101),
		ok:     [3]bool{false, true, false},
	}, {
		// Two halves of 52 keys make a script of 3642 bytes.
		name:   "two times 52 keys",
		policy: "or(" + allOf(0, 52) + "," + allOf(52, 52) + ")",
		ok:     [3]bool{false, true, false},
	}, {
		// A thresh of 68 keys runs 203 opcodes.
		name:   "67 of 68 keys",
		policy: "thresh(67," + keyPolicies(0, 68) + ")",
		ok:     [3]bool{false, true, false},
	}, {
		// An and of 14 keys is the most a redeem script of 520
		// bytes holds. A multi of 15 would fit, but the search makes
		// an and of a thresh that needs all of its keys.
		name:   "14 keys",
		policy: allOf(0, 14),
		ok:     [3]bool{true, true, true},
	}, {
		name:   "15 keys",
		policy: allOf(0, 15),
		ok:     [3]bool{true, true, false},
	}, {
		// The compiler picks each sub expression of a thresh by its
		// cost alone. For 2 of 21 keys that is jtv:pkh(K), and 21 of
		// those run more than the 201 opcodes of a P2WSH script,
		// which 21 of pk(K) would not. rust-miniscript fails on it
		// the same way, as its compile_thresh test notes.
		name:   "2 of 21 keys",
		policy: "thresh(2," + keyPolicies(0, 21) + ")",
		ok:     [3]bool{false, true, false},
	}}
	for _, test := range tests {
		for i, ctx := range []Context{P2WSH, P2TR, Legacy} {
			if test.ok[i] {
				requireCompiles(t, test.policy, ctx)
				continue
			}

			_, err := CompilePolicy(test.policy, ctx)
			require.ErrorContainsf(
				t, err, errNoMiniscript+ctx.String()+" context",
				"%s in %v", test.name, ctx,
			)
		}
	}
}

// TestCompilePolicyDepth checks a policy whose expression nests deeper than an
// expression may: every key of an and adds two levels to it.
func TestCompilePolicyDepth(t *testing.T) {
	t.Parallel()

	chain := func(n int) string {
		return fmt.Sprintf("thresh(%d,%s)", n, keyPolicies(0, n))
	}

	// The and of n keys nests 2n levels deep.
	fits := maxNestingDepth / 2
	requireCompiles(t, chain(fits), P2TR)

	_, err := CompilePolicy(chain(fits+1), P2TR)
	require.ErrorContains(t, err, "the miniscript the policy compiles to "+
		"is not valid: expression nests at least 403 levels deep")
}

// TestCompilePolicyTooComplex checks that the search gives up on a policy that
// takes it more sets of candidates than it is allowed, as ors nested in one
// another make it take: twice as many for every or.
func TestCompilePolicyTooComplex(t *testing.T) {
	t.Parallel()

	const tooComplex = "policy is too complex to compile"

	// or(or(or(pk(K0),pk(K1)),pk(K2)),...) over n keys.
	chain := func(n int) string {
		policy := "pk(K0)"
		for i := 1; i < n; i++ {
			policy = fmt.Sprintf("or(%s,pk(K%d))", policy, i)
		}

		return policy
	}
	sets := func(n int) int {
		p, err := parsePolicy(chain(n), P2WSH)
		require.NoError(t, err)

		c := newCompiler(P2WSH, maxCandidateSets)
		_, err = c.candidates(p, 1, optProb{})
		require.NoError(t, err)

		require.Len(t, c.cache, c.sets)

		return c.sets
	}

	// A chain of n keys takes 2^(n+1)-3 sets.
	for n := 2; n <= 7; n++ {
		require.Equal(t, 1<<(n+1)-3, sets(n), n)
	}

	// The search stops at the limit, not before it.
	const n = 7
	want, err := CompilePolicy(chain(n), P2WSH)
	require.NoError(t, err)

	node, err := compilePolicy(chain(n), P2WSH, sets(n))
	require.NoError(t, err)
	require.Equal(t, want.String(), node.String())

	for _, maxSets := range []int{sets(n) - 1, sets(n) / 2, 1, 0} {
		_, err = compilePolicy(chain(n), P2WSH, maxSets)
		require.ErrorContains(t, err, tooComplex, maxSets)
	}

	// The limit CompilePolicy sets is between what a chain of 12 keys
	// takes and what one of 13 does.
	require.Less(t, 1<<(12+1)-3, maxCandidateSets)
	require.Greater(t, 1<<(13+1)-3, maxCandidateSets)
}

// TestMistyped checks the table the search skips fragments by against
// typeCheck itself: over sub expressions of every basic type, with more and
// with fewer properties, the table never refuses what typeCheck accepts.
func TestMistyped(t *testing.T) {
	t.Parallel()

	// Analyzed expressions of each basic type.
	var zoo []*AST
	for _, expr := range []string{
		"0", "1", "pk(A)", "pkh(A)", "older(1)", "after(1)",
		"sha256(" + testHash32 + ")", "multi(1,A,B)", "l:older(1)",
		"n:older(1)", "j:pk(A)", "dv:older(1)", "and_v(v:pk(A),pk(B))",
		"or_b(pk(A),s:pk(B))", "or_d(pk(A),older(1))",
		"andor(pk(A),older(1),pk(B))", "thresh(1,pk(A),s:pk(B))",
		"pk_k(A)", "pk_h(A)", "and_v(v:pk(A),pk_k(B))",
		"or_i(pk_k(A),pk_h(B))",
		"v:pk(A)", "v:older(1)", "v:sha256(" + testHash32 + ")",
		"and_v(v:pk(A),v:pk(B))", "or_c(pk(A),v:older(1))",
		"s:pk(A)", "a:pk(A)", "a:older(1)", "a:sha256(" + testHash32 +
			")", "a:and_v(v:pk(A),older(1))",
	} {
		node, err := ParseInsane(expr, P2WSH)
		require.NoError(t, err, expr)
		zoo = append(zoo, node)
	}
	seen := make(map[basicType]bool)
	for _, node := range zoo {
		seen[node.basicType] = true
	}
	require.Len(t, seen, len(basicTypes))

	combination := func(args []*AST) int {
		index := 0
		for _, arg := range args {
			index = index<<2 | strings.IndexByte(
				basicTypes, arg.basicType[0],
			)
		}

		return index
	}

	table := mistyped()
	accepted := make(map[string]int)
	var try func(identifier string, args []*AST, n int)
	try = func(identifier string, args []*AST, n int) {
		if len(args) < n {
			for _, node := range zoo {
				try(identifier, append(args, node), n)
			}

			return
		}

		_, err := typeCheck(&AST{
			identifier: identifier,
			args:       slices.Clone(args),
		})
		if err != nil {
			return
		}
		accepted[identifier]++
		require.Falsef(t, table[identifier][combination(args)],
			"%s over %v", identifier, args)
	}
	for identifier, refused := range table {
		n := 1
		for 1<<(2*n) < len(refused) {
			n++
		}
		require.Len(t, refused, 1<<(2*n), identifier)

		try(identifier, nil, n)
		require.Positive(t, accepted[identifier], identifier)
	}

	// The wrappers and the fragments of two and three sub expressions,
	// and what a few of them take.
	require.Len(t, table, 14)
	takes := func(identifier string, bases string) bool {
		index := 0
		for i := range bases {
			index = index<<2 | strings.IndexByte(
				basicTypes, bases[i],
			)
		}

		return !table[identifier][index]
	}
	for _, test := range []struct {
		identifier string

		// takes are the basic types of the sub expressions the
		// fragment takes, one letter for each sub expression.
		takes []string
	}{
		{f_wrap_c, []string{"K"}},
		{f_wrap_d, []string{"V"}},
		{f_wrap_a, []string{"B"}},
		{f_wrap_s, []string{"B"}},
		{f_wrap_v, []string{"B"}},
		{f_wrap_j, []string{"B"}},
		{f_wrap_n, []string{"B"}},
		{f_and_b, []string{"BW"}},
		{f_or_b, []string{"BW"}},
		{f_or_c, []string{"BV"}},
		{f_or_d, []string{"BB"}},
		{f_and_v, []string{"VB", "VK", "VV"}},
		{f_or_i, []string{"BB", "KK", "VV"}},
		{f_andor, []string{"BBB", "BKK", "BVV"}},
	} {
		for combination := range table[test.identifier] {
			bases := make([]byte, len(test.takes[0]))
			for i := range bases {
				shift := 2 * (len(bases) - 1 - i)
				bases[i] = basicTypes[combination>>shift&3]
			}
			require.Equalf(
				t, slices.Contains(test.takes, string(bases)),
				takes(test.identifier, string(bases)),
				"%s over %s", test.identifier, bases,
			)
		}
	}
}

// TestCompilePolicyDeterministic checks that a policy compiles to the same
// expression every time, also when several are compiled at once.
func TestCompilePolicyDeterministic(t *testing.T) {
	t.Parallel()

	policies := []string{
		"or(pk(A),pk(B))",
		"and(pk(A),or(pk(B),or(pk(C),older(5))))",
		"or(3@and(pk(A),pk(B)),2@and(pk(C),or(7@pk(D),1@pk(E))))",
		"thresh(2,pk(A),and(pk(B),older(5)),or(pk(C),pk(D)))",
		"or(127@thresh(3," + keyPolicies(0, 5) + ")," +
			"1@and(older(10000),thresh(2," + keyPolicies(5, 3) +
			")))",
	}

	var wg sync.WaitGroup
	for _, policy := range policies {
		for _, ctx := range []Context{P2WSH, P2TR, Legacy} {
			want := requireCompiles(t, policy, ctx).String()

			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()

					node, err := CompilePolicy(policy, ctx)
					if err != nil || node.String() != want {
						t.Errorf("%s in %v: got %v, %v",
							policy, ctx, node, err)
					}
				}()
			}
		}
	}
	wg.Wait()
}

// TestCandidateKey checks the three things the compiler does with the type of
// a candidate, which have to match rust-miniscript's for the two to return the
// same expression: the key a type is turned into, the order of the keys, and
// which key is a subtype of which.
func TestCandidateKey(t *testing.T) {
	t.Parallel()

	sha := "sha256(" + testHash32 + ")"
	tests := []struct {
		expr string
		ctx  Context
		want candidateKey
	}{{
		expr: "pk_k(A)",
		want: candidateKey{
			base: typeK, input: inputOneNonZero, d: true, u: true,
			dissat: dissatUnique, s: true,
		},
	}, {
		expr: "pk_h(A)",
		want: candidateKey{
			base: typeK, input: inputAnyNonZero, d: true, u: true,
			dissat: dissatUnique, s: true,
		},
	}, {
		expr: "pk(A)",
		want: candidateKey{
			base: typeB, input: inputOneNonZero, d: true, u: true,
			dissat: dissatUnique, s: true, verify: true,
		},
	}, {
		expr: "older(1)",
		want: candidateKey{
			base: typeB, input: inputZero, dissat: dissatNone,
		},
	}, {
		expr: sha,
		want: candidateKey{
			base: typeB, input: inputOneNonZero, d: true, u: true,
			dissat: dissatUnknown, verify: true,
		},
	}, {
		expr: "multi(1,A,B)",
		want: candidateKey{
			base: typeB, input: inputAnyNonZero, d: true, u: true,
			dissat: dissatUnique, s: true, verify: true,
		},
	}, {
		expr: "multi_a(1,A,B)",
		ctx:  P2TR,
		want: candidateKey{
			base: typeB, input: inputAny, d: true, u: true,
			dissat: dissatUnique, s: true, verify: true,
		},
	}, {
		expr: "v:pk(A)",
		want: candidateKey{
			base: typeV, input: inputOneNonZero, dissat: dissatNone,
			s: true,
		},
	}, {
		expr: "s:pk(A)",
		want: candidateKey{
			base: typeW, input: inputAny, d: true, u: true,
			dissat: dissatUnique, s: true, verify: true,
		},
	}, {
		expr: "a:pk(A)",
		want: candidateKey{
			base: typeW, input: inputAny, d: true, u: true,
			dissat: dissatUnique, s: true,
		},
	}, {
		expr: "l:older(1)",
		want: candidateKey{
			base: typeB, input: inputOne, d: true,
			dissat: dissatUnique,
		},
	}, {
		expr: "and_v(v:pk(A)," + sha + ")",
		want: candidateKey{
			base: typeB, input: inputAnyNonZero, u: true,
			dissat: dissatNone, s: true, verify: true,
		},
	}}
	for _, test := range tests {
		node, err := ParseInsane(test.expr, test.ctx)
		require.NoError(t, err, test.expr)
		require.Equal(t, test.want, keyOf(node), test.expr)
	}

	// Each key ranks below the next: the basic types in the order B, K,
	// V, W, then the inputs, and then each property, with false before
	// true and the earlier property before the later one.
	base := candidateKey{base: typeB, input: inputZero, dissat: dissatNone}
	with := func(change func(*candidateKey)) candidateKey {
		key := base
		change(&key)

		return key
	}
	ordered := []candidateKey{
		base,
		with(func(k *candidateKey) { k.verify = true }),
		with(func(k *candidateKey) { k.s = true }),
		with(func(k *candidateKey) { k.dissat = dissatUnique }),
		with(func(k *candidateKey) { k.dissat = dissatUnknown }),
		with(func(k *candidateKey) { k.u = true }),
		with(func(k *candidateKey) { k.d = true }),
		with(func(k *candidateKey) { k.input = inputOne }),
		with(func(k *candidateKey) { k.input = inputAny }),
		with(func(k *candidateKey) { k.input = inputOneNonZero }),
		with(func(k *candidateKey) { k.input = inputAnyNonZero }),
		with(func(k *candidateKey) { k.base = typeK }),
		with(func(k *candidateKey) { k.base = typeV }),
		with(func(k *candidateKey) { k.base = typeW }),
	}
	for i := 1; i < len(ordered); i++ {
		require.Lessf(t, ordered[i-1].rank(), ordered[i].rank(),
			"%+v and %+v", ordered[i-1], ordered[i])
	}

	// A later field never outweighs an earlier one.
	all := candidateKey{
		base: typeB, input: inputAnyNonZero, d: true, u: true,
		dissat: dissatUnknown, s: true, verify: true,
	}
	require.Less(t, all.rank(), with(func(k *candidateKey) {
		k.base = typeK
	}).rank())
	all.input = inputZero
	require.Less(t, all.rank(), with(func(k *candidateKey) {
		k.input = inputOne
	}).rank())

	// A key is a subtype of itself, and of the keys that only lack
	// properties it has.
	full := candidateKey{
		base: typeB, input: inputOneNonZero, d: true, u: true,
		dissat: dissatUnique, s: true,
	}
	lacking := []func(*candidateKey){
		func(k *candidateKey) { k.d = false },
		func(k *candidateKey) { k.u = false },
		func(k *candidateKey) { k.s = false },
		func(k *candidateKey) { k.dissat = dissatUnknown },
		func(k *candidateKey) { k.input = inputOne },
		func(k *candidateKey) { k.input = inputAnyNonZero },
		func(k *candidateKey) { k.input = inputAny },
	}
	require.True(t, full.isSubtype(full))
	for i, lack := range lacking {
		other := full
		lack(&other)
		require.Truef(t, full.isSubtype(other), "case %d", i)
		require.Falsef(t, other.isSubtype(full), "case %d", i)
	}

	// Keys of another basic type, or with another VERIFY form, are not
	// related, and neither are two different ways of dissatisfying or
	// two inputs that do not imply each other.
	unrelated := []struct {
		change func(*candidateKey)
		from   candidateKey
	}{
		{func(k *candidateKey) { k.base = typeW }, full},
		{func(k *candidateKey) { k.verify = true }, full},
		{func(k *candidateKey) { k.dissat = dissatNone }, full},
		{func(k *candidateKey) { k.input = inputZero }, full},
		{
			func(k *candidateKey) { k.input = inputAnyNonZero },
			candidateKey{base: typeB, input: inputOne},
		},
		{
			func(k *candidateKey) { k.input = inputOne },
			candidateKey{base: typeB, input: inputZero},
		},
	}
	for i, test := range unrelated {
		other := test.from
		test.change(&other)
		require.Falsef(t, test.from.isSubtype(other), "case %d", i)
		require.Falsef(t, other.isSubtype(test.from), "case %d", i)
	}

	// Every input is a subtype of the one that says nothing.
	for input := inputZero; input <= inputAnyNonZero; input++ {
		key := candidateKey{base: typeB, input: input}
		any := candidateKey{base: typeB, input: inputAny}
		require.True(t, key.isSubtype(any), input)
	}
}

// semanticPolicies are policies over the keys, the locks and the hash that
// checkSemanticNode knows, chosen so that between them the expressions they
// compile to use every fragment and every wrapper the compiler emits, but for
// the three hashes other than sha256, which go through the same code.
var semanticPolicies = []string{
	"pk(A)",
	"and(pk(A),pk(B))",
	"or(pk(A),pk(B))",
	"or(99@pk(A),1@pk(B))",
	"or(pk(A),or(pk(B),pk(C)))",
	"and(or(pk(A),pk(B)),or(pk(C),pk(D)))",
	"or(and(pk(A),pk(B)),and(pk(C),pk(D)))",
	"and(pk(A),older(2))",
	"and(pk(A),after(2))",
	"or(pk(A),and(pk(B),older(2)))",
	"or(99@pk(A),1@and(pk(B),after(2)))",
	"and(pk(A),or(pk(B),older(2)))",
	"and(pk(A),or(99@pk(B),after(2)))",
	"thresh(2,pk(A),pk(B),pk(C))",
	"thresh(1,pk(A),pk(B),pk(C),pk(D))",
	"thresh(3,pk(A),pk(B),pk(C),pk(D))",
	"thresh(3,pk(A),pk(B),pk(C))",
	"thresh(2,pk(A),pk(B),older(2))",
	"thresh(2,pk(A),pk(B),after(2))",
	"thresh(3,pk(A),pk(B),pk(C),older(2))",
	"thresh(2,pk(A),and(pk(B),older(2)),and(pk(C),after(2)))",
	"thresh(1,pk(A),and(pk(B),older(2)))",
	"thresh(2,or(pk(A),pk(B)),pk(C),pk(D))",
	"or(thresh(2,pk(A),pk(B),pk(C)),and(pk(D),older(2)))",
	"or(1@thresh(2,pk(A),pk(B),pk(C)),9@pk(D))",
	"and(thresh(2,pk(A),pk(B),pk(C)),or(pk(D),after(2)))",
	"or(and(pk(A),older(2)),and(pk(B),after(2)))",
	"or(9@and(pk(A),older(2)),1@or(pk(B),and(pk(C),pk(D))))",
	"and(or(9@pk(A),1@and(pk(B),older(2))),or(pk(C),pk(D)))",
	"or(1@pk(A),9@or(1@pk(B),9@or(1@pk(C),9@pk(D))))",
	"or(1@pk(A),100@pk(B))",
	"or(100@pk(A),5@pk(B))",
	"thresh(1,and(pk(A),pk(B)),pk(C))",
	"and(pk(A),thresh(1,older(2),pk(B)))",
	"thresh(2,thresh(1,pk(A),older(2)),pk(B),pk(C),pk(D))",
	"thresh(2,pk(A),and(thresh(1,pk(B),pk(C)),older(2)),after(2))",

	// Some of them with the hash in place of a few of the keys'
	// conditions.
	"and(pk(A)," + semanticHash() + ")",
	"or(pk(A),and(pk(B)," + semanticHash() + "))",
	"or(and(pk(A)," + semanticHash() + "),and(pk(B),older(2)))",
	"thresh(2,pk(A),pk(B)," + semanticHash() + ")",
	"and(pk(A),thresh(2,older(2)," + semanticHash() + ",pk(B)))",
	"and(pk(A),or(pk(B)," + semanticHash() + "))",
	"or(pk(A),and(pk(B),or(pk(C)," + semanticHash() + ")))",
	"or(pk(A),and(pk(B),or(and(pk(C)," + semanticHash() +
		"),older(2))))",
}

// semanticHash is the hash of the preimage checkSemanticNode provides.
func semanticHash() string {
	return fmt.Sprintf("sha256(%x)", chainhash.HashB(semanticPreimage()))
}

// possibleFor returns whether the facts allow a spend under the policy, read
// off the policy itself.
func (p *concretePolicy) possibleFor(a semanticAssets) bool {
	count := 0
	for _, sub := range p.subs {
		if sub.possibleFor(a) {
			count++
		}
	}

	switch p.fragment {
	case f_pk:
		return a.keys&(1<<(p.leaf.args[0].identifier[0]-'A')) != 0

	case f_sha256:
		return a.preimage

	case f_older:
		return a.guardAvailable(2)

	case f_after:
		return a.guardAvailable(3)

	case policyAnd:
		return count == len(p.subs)

	case policyOr:
		return count >= 1

	case f_thresh:
		return count >= p.k
	}

	panic("possibleFor knows no " + p.fragment)
}

// TestCompileSemanticSpending compiles policies and spends the script of each
// result in the script engine, for every subset of the keys and of the
// preimage and for transactions that meet the time locks or do not. The spend
// has to go through exactly when the policy allows it.
func TestCompileSemanticSpending(t *testing.T) {
	t.Parallel()

	facts := []semanticAssets{
		{version: 2, sequence: 1, locktime: 1},
		{version: 2, sequence: 2, locktime: 2},
		{version: 1, sequence: 2, locktime: 2},
		{version: 2, sequence: 1<<22 | 2, locktime: 500000000},
		{version: 2, sequence: 0xffffffff, locktime: 2},
	}

	seen := make(map[string]bool)
	for _, policy := range semanticPolicies {
		for _, ctx := range []Context{P2WSH, P2TR} {
			p, err := parsePolicy(policy, ctx)
			require.NoError(t, err, policy)

			compiled := requireCompiles(t, policy, ctx)
			_, err = compiled.Clone().apply(
				func(node *AST) (*AST, error) {
					seen[node.identifier] = true
					return node, nil
				},
			)
			require.NoError(t, err)

			// Only a time lock makes a spend depend on the
			// transaction, and only a hash on the preimage.
			policyFacts, masks := facts, uint8(32)
			if !strings.Contains(policy, "older(") &&
				!strings.Contains(policy, "after(") {

				policyFacts = facts[1:2]
			}
			if !strings.Contains(policy, "sha256(") {
				masks = 16
			}

			for _, a := range policyFacts {
				for mask := range masks {
					a.keys = mask & 15
					a.preimage = mask&16 != 0

					// ApplyVars changes the tree, so every
					// spend gets one of its own.
					checkSemanticNode(
						t, compiled.Clone(),
						p.possibleFor(a), a, ctx,
					)
				}
			}
		}
	}

	// Every fragment and wrapper the compiler emits was spent, but for the
	// three hashes other than sha256. The l:, u: and t: wrappers are the
	// or_i with a 0 and the and_v with a 1.
	for _, identifier := range []string{
		f_0, f_1, f_pk_k, f_pk_h, f_older, f_after, f_sha256, f_andor,
		f_and_v, f_and_b, f_or_b, f_or_c, f_or_d, f_or_i, f_thresh,
		f_multi, f_multi_a, f_wrap_a, f_wrap_s, f_wrap_c, f_wrap_d,
		f_wrap_v, f_wrap_j, f_wrap_n,
	} {
		require.Truef(t, seen[identifier], "no compiled expression "+
			"has a %s", identifier)
	}
}

// compileVector is a line of testdata/compiled_from_rust.tsv: a policy and
// what rust-miniscript compiles it to in P2WSH and in P2TR, which is empty
// where it refuses the policy.
type compileVector struct {
	policy  string
	wsh, tr string
}

// readCompileVectors reads testdata/compiled_from_rust.tsv.
func readCompileVectors(t testing.TB) []compileVector {
	t.Helper()

	data, err := os.ReadFile("testdata/compiled_from_rust.tsv")
	require.NoError(t, err)

	var vectors []compileVector
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "" {
			continue
		}

		fields := strings.Split(line, "\t")
		require.Len(t, fields, 3, line)
		vector := compileVector{policy: fields[0]}
		if fields[1] != "ERR" {
			vector.wsh = fields[1]
		}
		if fields[2] != "ERR" {
			vector.tr = fields[2]
		}
		vectors = append(vectors, vector)
	}
	require.NotEmpty(t, vectors)

	return vectors
}

// TestCompilePolicyRustVectors compiles the policies of
// testdata/compiled_from_rust.tsv. In P2WSH and in P2TR the compiler has to
// return the expression rust-miniscript returns, and refuse what it refuses.
// In Legacy, where the two differ, whatever compiles has to lift to its policy
// like any other result.
func TestCompilePolicyRustVectors(t *testing.T) {
	t.Parallel()

	vectors := readCompileVectors(t)

	tests := []struct {
		ctx  Context
		want func(compileVector) string
	}{
		{P2WSH, func(v compileVector) string { return v.wsh }},
		{P2TR, func(v compileVector) string { return v.tr }},
	}
	for _, test := range tests {
		t.Run(test.ctx.String(), func(t *testing.T) {
			t.Parallel()

			ctx, compiled := test.ctx, 0
			for _, vector := range vectors {
				policy, want := vector.policy, test.want(vector)
				// rust refuses these for a reason of the
				// policy or for finding no expression within
				// the limits, never for running out of sets,
				// which has no limit there.
				if want == "" {
					_, err := CompilePolicy(policy, ctx)
					require.Error(t, err, policy)
					require.NotContains(
						t, err.Error(), "too complex",
						policy,
					)

					continue
				}

				node := requireCompiles(t, policy, ctx)
				require.Equal(t, want, node.String(), policy)
				compiled++
			}
			require.Positive(t, compiled)
		})
	}

	t.Run(Legacy.String(), func(t *testing.T) {
		t.Parallel()

		compiled, refused := 0, 0
		for _, vector := range vectors {
			_, err := CompilePolicy(vector.policy, Legacy)
			if err != nil {
				refused++
				continue
			}

			requireCompiles(t, vector.policy, Legacy)
			compiled++
		}
		require.Positive(t, compiled)
		require.Positive(t, refused)
	})
}

// maxFuzzPolicy bounds the size of a policy FuzzCompilePolicy compiles. The
// search takes a time that grows fast with the size of a policy, up to where
// the limit on its sets of candidates stops it, and without the bound the
// fuzzer would spend its run on large policies that all take that long. Ors
// nested a dozen deep take about as long and fit under it.
const maxFuzzPolicy = 200

// FuzzCompilePolicy compiles arbitrary text as a policy in each context.
// Whatever compiles has to be the expression Parse reads back, has to lift to
// its policy, has to compile to the same expression again, and has to have a
// script and a satisfaction once every key signs and every lock is met.
func FuzzCompilePolicy(f *testing.F) {
	for i, vector := range readCompileVectors(f) {
		// A sample of the vectors keeps the seed run of every go test
		// short; TestCompilePolicyRustVectors compiles all of them.
		if i%25 == 0 && len(vector.policy) <= maxFuzzPolicy {
			f.Add(vector.policy)
		}
	}
	for _, policy := range semanticPolicies {
		f.Add(policy)
	}
	f.Add("")
	f.Add("or(2@pk(A),1@and(pk(B),hash160(" + testHash20 + ")))")
	f.Add("and(pk(A),sha256(H))")

	f.Fuzz(func(t *testing.T, policy string) {
		if len(policy) > maxFuzzPolicy {
			return
		}

		for _, ctx := range []Context{P2WSH, P2TR, Legacy} {
			node, err := CompilePolicy(policy, ctx)
			if err != nil {
				continue
			}
			expr := node.String()

			parsed, err := Parse(expr, ctx)
			require.NoError(t, err, policy)
			require.Equal(t, parsed, node, policy)

			again, err := CompilePolicy(policy, ctx)
			require.NoError(t, err, policy)
			require.Equal(t, expr, again.String(), policy)

			p, err := parsePolicy(policy, ctx)
			require.NoError(t, err, policy)

			// Lift fails only on a hash written as hex of the wrong
			// size.
			if lifted, err := node.Lift(); err == nil {
				want := liftPolicy(t, p).Normalize()
				require.Equal(
					t, sortedPolicy(want),
					sortedPolicy(lifted), policy,
				)
			}

			exerciseCompiled(t, node, p, ctx)
		}
	})
}

// exerciseCompiled gives every key and every hash of a compiled policy a value
// and checks that the expression then has a script of the size the analysis
// computed, and a satisfaction no larger than the analysis computed, when
// every signature and every preimage is to be had and every lock is met.
func exerciseCompiled(t *testing.T, node *AST, p *concretePolicy,
	ctx Context) {

	t.Helper()

	// A value of the size its fragment takes for each identifier. An
	// identifier that is both a key and a hash, or two kinds of hash,
	// cannot have both sizes, and ApplyVars then fails.
	values := make(map[string][]byte)
	var collect func(p *concretePolicy)
	collect = func(p *concretePolicy) {
		for _, sub := range p.subs {
			collect(sub)
		}
		if p.leaf == nil || len(p.leaf.args) == 0 {
			return
		}

		identifier := p.leaf.args[0].identifier
		digest := sha256.Sum256([]byte(identifier))
		switch p.fragment {
		case f_pk:
			values[identifier] = digest[:]
			if ctx != P2TR {
				values[identifier] = append(
					[]byte{0x02}, digest[:]...,
				)
			}

		case f_sha256, f_hash256:
			values[identifier] = digest[:]

		case f_ripemd160, f_hash160:
			values[identifier] = digest[:20]
		}
	}
	collect(p)

	err := node.ApplyVars(func(identifier string) ([]byte, error) {
		return values[identifier], nil
	})
	if err != nil {
		return
	}

	script, err := node.Script()
	require.NoError(t, err, node.String())
	require.Len(t, script, node.ScriptLen(), node.String())

	sigLen := 72
	if ctx == P2TR {
		sigLen = 65
	}
	witness, err := node.Satisfy(&Satisfier{
		Sign: func([]byte) ([]byte, bool) {
			return make([]byte, sigLen), true
		},
		Preimage: func(string, []byte) ([]byte, bool) {
			return make([]byte, 32), true
		},
		CheckOlder: func(uint32) (bool, error) {
			return true, nil
		},
		CheckAfter: func(uint32) (bool, error) {
			return true, nil
		},
	})
	require.NoError(t, err, node.String())

	stated, err := node.MaxSatisfactionSize()
	require.NoError(t, err, node.String())
	require.LessOrEqual(t, witnessSize(witness), stated, node.String())
}

// BenchmarkCompilePolicy compiles policies of a few sizes: a key, a key with a
// timelocked fallback, the BOLT #3 received HTLC, a federation with an
// emergency path, and the policy of sixteen conditions of the compile_q test
// of rust-miniscript's compiler, with the keys it repeats renamed.
func BenchmarkCompilePolicy(b *testing.B) {
	const sha = "sha256(" + testHash32 + ")"

	benchmarks := []struct {
		name, policy string
	}{{
		name:   "key",
		policy: "pk(A)",
	}, {
		name:   "fallback",
		policy: "or(99@pk(A),1@and(pk(B),older(144)))",
	}, {
		name: "htlc",
		policy: "or(pk(A),and(pk(B),or(and(pk(C),hash160(" +
			testHash20 + ")),older(1008))))",
	}, {
		name: "federation",
		policy: "or(127@thresh(3," + keyPolicies(0, 5) + ")," +
			"1@and(older(10000),thresh(2," + keyPolicies(5, 3) +
			")))",
	}, {
		name: "large",
		policy: "and(and(and(or(127@thresh(2,pk(A),pk(B),thresh(2," +
			"or(127@pk(C),1@pk(D)),after(100),or(and(pk(E)," +
			"after(200)),and(pk(F)," + sha + ")),pk(G)))," +
			"1@pk(H))," + sha + "),or(127@pk(I),1@after(300)))," +
			"or(127@after(400),pk(J)))",
	}}
	for _, bench := range benchmarks {
		for _, ctx := range []Context{P2WSH, P2TR} {
			b.Run(bench.name+"/"+ctx.String(), func(b *testing.B) {
				b.ReportAllocs()
				policy := bench.policy
				for range b.N {
					_, err := CompilePolicy(policy, ctx)
					if err != nil {
						require.FailNow(b, err.Error())
					}
				}
			})
		}
	}
}
