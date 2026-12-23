package miniscript

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// CompilePolicy compiles a spending policy into a miniscript expression for
// the given script context, P2WSH, P2TR or Legacy, looking for the expression
// that is cheapest to spend.
//
// A policy says what it takes to spend an output and leaves out how a script
// checks it. It is written with these fragments:
//
//	pk(KEY)              a signature for the key
//	after(N)             the absolute time lock N
//	older(N)             the relative time lock N
//	sha256(H)            the preimage of the hash, as do hash256(H),
//	                     ripemd160(H) and hash160(H)
//	and(X,Y)             both sub policies
//	or(X,Y)              either sub policy
//	thresh(K,X1,...,Xn)  K of the n sub policies
//
// Keys, hashes and numbers are written and checked as in a miniscript
// expression, and the keys and hashes come out in the expression the way they
// went in. A branch of an or can be given a weight, as in
// or(99@pk(A),1@pk(B)), which tells the compiler how much more often a spend
// goes through that branch than through the other one. Without a weight a
// branch has a weight of 1.
//
// The expression is sane, as Parse requires: the policy has to ask for a
// signature on every spending path and has to have an expression that is not
// malleable. Its cost is the size of the script plus the size of the witness
// that satisfies it, averaged over the branches by their weights. The compiler
// does not try every expression of a policy and the one it returns is not
// always the cheapest there is. It can also change from one version of the
// package to the next, so what identifies an output is the expression and not
// the policy it was compiled from.
//
// The search is a port of rust-miniscript's policy compiler
// (src/policy/compiler.rs). In the P2WSH and P2TR contexts it returns the
// expression rust-miniscript returns, but for the cases the package's README
// lists, most of them where the limits of the package differ from rust's. In
// the Legacy context it does without the or_i fragment and the d: wrapper,
// which Parse refuses there and which rust-miniscript's compiler at 698b97f
// still uses. Like rust-miniscript's, it takes twice the time for every or
// nested in another one, and unlike it, it returns an error for a policy that
// nests them too deep instead of running on. One of many sub policies written
// as a thresh(1,...) does not nest, and compiles in a fraction of the time.
func CompilePolicy(policy string, ctx Context) (*AST, error) {
	return compilePolicy(policy, ctx, maxCandidateSets)
}

// compilePolicy is CompilePolicy with a search that gives up after maxSets
// sets of candidates.
func compilePolicy(policy string, ctx Context, maxSets int) (*AST, error) {
	// Parse checks no op or witness limit in a context that is none of the
	// three, and the compiler would return an expression that is valid in
	// none of them.
	if ctx > Legacy {
		return nil, fmt.Errorf("cannot compile a policy in an %v", ctx)
	}

	p, err := parsePolicy(policy, ctx)
	if err != nil {
		return nil, err
	}
	if err := p.check(); err != nil {
		return nil, err
	}

	c := newCompiler(ctx, maxSets)
	set, err := c.candidates(p, 1, optProb{})
	if err != nil {
		return nil, err
	}

	// Of the expressions that can be a script on their own, the one that
	// is cheapest when it is always satisfied.
	best, ok := set.best(func(cand candidate) bool {
		return cand.node.basicType == typeB
	})
	if !ok {
		return nil, c.errNoFit()
	}

	// The candidates are nodes of the shape Parse ends up with, but share
	// their sub expressions with each other. Parsing the expression the
	// best one is written as gives a tree of its own, the one Parse gives
	// that expression, and checks it the way Parse checks any other: that
	// it needs a signature, as its policy does, among the rest.
	node, err := Parse(best.node.String(), ctx)
	if err != nil {
		return nil, fmt.Errorf("the miniscript the policy compiles to "+
			"is not valid: %w", err)
	}

	return node, nil
}

// maxCandidateSets is the number of sets of candidates the search for the
// miniscript of a policy may go through before it gives up.
//
// A set is the candidates of one sub policy under one pair of probabilities,
// and each branch of an or is compiled under several, so every or nested in
// another doubles the sets of what is inside it: or(or(pk(A),pk(B)),pk(C)) and
// so on over n keys takes 2^(n+1)-3 of them, which is 16,381 for 13 keys and
// over two million for 20, with the time and the memory to match.
// rust-miniscript's compiler has no such limit and goes on.
//
// The limit is far above what a policy takes that does not nest ors that
// deep: of the policies of the comparison in testdata/README.md, 999 in a
// thousand take fewer than 430 sets.
const maxCandidateSets = 10000

// optProb is a probability that may not be there, as the probability that a
// fragment gets dissatisfied is not when nothing ever dissatisfies it.
type optProb struct {
	valid bool
	value float64
}

// someProb returns the probability p.
func someProb(p float64) optProb {
	return optProb{valid: true, value: p}
}

// The number of witness elements a fragment takes, which is what the z, o and
// n properties say of it, as the values and in the order rust-miniscript has
// them.
const (
	inputZero       = iota // z
	inputOne               // o
	inputAny               // none of the three
	inputOneNonZero        // o and n
	inputAnyNonZero        // n
)

// The dissatisfactions of a fragment, which is what the f and e properties say
// of it, as the values and in the order rust-miniscript has them.
const (
	dissatNone    = iota // f
	dissatUnique         // e
	dissatUnknown        // neither
)

// candidateKey is what tells the candidates of a policy apart: the type of the
// fragment, and whether a v: wrapper around it costs no opcode. The compiler
// keeps the cheapest candidate of each key, since a fragment with more
// properties, or with a VERIFY form of its last opcode, fits where a cheaper
// one without them does not.
type candidateKey struct {
	base   basicType
	input  int
	d, u   bool
	dissat int
	s      bool
	verify bool
}

// keyOf returns the key of an analyzed fragment. The fragment is not
// malleable, so its m property, which is part of the type, is left out.
func keyOf(node *AST) candidateKey {
	props := node.props
	key := candidateKey{
		base:   node.basicType,
		input:  inputAny,
		d:      props.d,
		u:      props.u,
		dissat: dissatUnknown,
		s:      props.s,
		verify: props.canCollapseVerify,
	}

	switch {
	case props.z:
		key.input = inputZero

	case props.o && props.n:
		key.input = inputOneNonZero

	case props.o:
		key.input = inputOne

	case props.n:
		key.input = inputAnyNonZero
	}

	switch {
	case props.f:
		key.dissat = dissatNone

	case props.e:
		key.dissat = dissatUnique
	}

	return key
}

// rank returns a number that orders the keys the way rust-miniscript orders
// them: by basic type, then by each of the other fields, false before true.
// The candidates of a policy are kept in this order, which decides between two
// candidates of the same cost.
func (k candidateKey) rank() int {
	bit := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}

	// B, K, V and W happen to be in the order of their letters.
	rank := int(k.base[0])
	rank = rank*5 + k.input
	rank = rank*2 + bit(k.d)
	rank = rank*2 + bit(k.u)
	rank = rank*3 + k.dissat
	rank = rank*2 + bit(k.s)
	rank = rank*2 + bit(k.verify)

	return rank
}

// isSubtype returns whether a fragment of key k fits wherever a fragment of
// the other key does: it has the same basic type and the same VERIFY form, and
// has every property the other one has. A key is a subtype of itself.
func (k candidateKey) isSubtype(other candidateKey) bool {
	// A fragment that takes one non-zero element takes one element, and
	// takes a non-zero top element. Any fragment takes some number.
	input := k.input == other.input || other.input == inputAny ||
		k.input == inputOneNonZero && (other.input == inputOne ||
			other.input == inputAnyNonZero)

	dissat := k.dissat == other.dissat || other.dissat == dissatUnknown

	return k.base == other.base && k.verify == other.verify &&
		input && dissat && (k.d || !other.d) && (k.u || !other.u) &&
		(k.s || !other.s)
}

// candidate is a miniscript fragment a policy can be compiled to, along with
// what the compiler compares the candidates of a policy by.
type candidate struct {
	// node is the fragment, analyzed.
	node *AST

	// key is the type the candidate is kept under, and rank its place
	// among the candidates of the policy.
	key  candidateKey
	rank int

	// satCost is the size in bytes of the witness elements that satisfy
	// the fragment, averaged over its branches by their weights.
	satCost float64

	// dissatCost is the size in bytes of the witness elements that
	// dissatisfy the fragment. It only means something for a fragment
	// that has the d property.
	dissatCost float64

	// cost is the cost of the candidate in the set it is in, which
	// depends on how likely the set takes the policy to be satisfied and
	// to be dissatisfied.
	cost float64
}

// candidateSet holds the candidates of a policy for one probability of the
// policy being satisfied and one of it being dissatisfied: the cheapest
// fragment of each key that no fragment of a subtype is as cheap as.
type candidateSet struct {
	satProb    float64
	dissatProb optProb

	// elems are the candidates, ordered by rank.
	elems []candidate

	// wrapped is set once the candidates of the policy that never get
	// dissatisfied have been wrapped into the set. See add.
	wrapped bool
}

// costOf returns the cost of a candidate in this set: the size of its script,
// plus the sizes of its satisfaction and of its dissatisfaction weighed by how
// likely each is. A candidate that cannot be dissatisfied has an infinite cost
// in a set that expects dissatisfactions.
//
// The products here and in the rest of the file are converted to float64
// explicitly. Go may otherwise compute x*y + z in a single step that rounds
// once (as it does on arm64), and the result decides between candidates, so
// the same policy could compile to different expressions on two machines.
func (s *candidateSet) costOf(cand candidate) float64 {
	cost := float64(cand.node.scriptLen) + float64(cand.satCost*s.satProb)
	if !s.dissatProb.valid {
		return cost
	}
	if !cand.node.props.d {
		return math.Inf(1)
	}

	return cost + float64(s.dissatProb.value*cand.dissatCost)
}

// insert puts a candidate into the set unless the set has one that fits
// wherever it does and is not more expensive. It removes the candidates the
// new one makes useless in the same way, and returns whether it went in.
func (s *candidateSet) insert(cand candidate) bool {
	cand.cost = s.costOf(cand)

	for _, elem := range s.elems {
		if elem.key.isSubtype(cand.key) && elem.cost <= cand.cost {
			return false
		}
	}

	s.elems = slices.DeleteFunc(s.elems, func(elem candidate) bool {
		return cand.key.isSubtype(elem.key) && elem.cost >= cand.cost
	})

	i, _ := slices.BinarySearchFunc(
		s.elems, cand.rank, func(elem candidate, rank int) int {
			return elem.rank - rank
		},
	)
	s.elems = slices.Insert(s.elems, i, cand)

	return true
}

// best returns the cheapest candidate of the set that match accepts, and the
// first one in the order of the set if several cost the same.
func (s *candidateSet) best(match func(candidate) bool) (candidate, bool) {
	var (
		best  candidate
		found bool
	)
	for _, elem := range s.elems {
		if !match(elem) {
			continue
		}
		if !found || elem.cost < best.cost {
			best, found = elem, true
		}
	}

	return best, found
}

// compiler holds the state of one CompilePolicy call.
type compiler struct {
	ctx Context

	// zero and one are the fragments 0 and 1, which and_n and the l:, u:
	// and t: wrappers are made of.
	zero, one candidate

	// sets is the number of sets of candidates the search has started on,
	// and maxSets the number it may start on. See maxCandidateSets.
	sets, maxSets int

	// cache holds the candidates found so far, by policy and by the two
	// probabilities they were found for.
	cache map[cacheKey]cacheEntry

	// chains holds the and(and(X1,X2),...,Xn) of each thresh(n,X1,...,Xn)
	// compiled so far.
	chains map[*concretePolicy]*concretePolicy
}

// cacheKey identifies a set of candidates.
type cacheKey struct {
	policy     *concretePolicy
	satProb    float64
	dissatProb optProb
}

// cacheEntry is the outcome of looking for the candidates of a cacheKey.
type cacheEntry struct {
	set *candidateSet
	err error
}

// newCompiler returns a compiler for the given script context, whose search
// gives up after maxSets sets of candidates.
func newCompiler(ctx Context, maxSets int) *compiler {
	c := &compiler{
		ctx:     ctx,
		maxSets: maxSets,
		cache:   make(map[cacheKey]cacheEntry),
		chains:  make(map[*concretePolicy]*concretePolicy),
	}

	// Neither is a candidate of any policy. The fragments made of them
	// either have a cost that does not depend on theirs, or read the cost
	// of satisfying a 0, which never happens, with a weight of zero.
	c.zero = c.leaf(f_0)
	c.one = c.leaf(f_1)

	return c
}

// errNoFit returns the error for a policy the search finds no miniscript for:
// every candidate takes a fragment the context does not allow or goes over one
// of its resource limits.
func (c *compiler) errNoFit() error {
	return fmt.Errorf("the compiler found no miniscript for the policy "+
		"that fits the %v context", c.ctx)
}

// The passes of ParseInsane that analyze a candidate once typeCheck has taken
// it: the ones that finish its type, and the ones that measure its script and
// its satisfactions.
var (
	typePasses = [...]func(*AST) (*AST, error){
		checkContextFragments,
		canCollapseVerify,
		malleabilityCheck,
	}

	sizePasses = [...]func(*AST) (*AST, error){
		computeScriptLen,
		computeOpCount,
		computeStackSize,
		computeSatSize,
		computeExecStack,
	}
)

// basicTypes are the four basic types, each at the index it has in a
// combination of mistyped.
const basicTypes = "BKVW"

// mistyped returns, for each wrapper and each fragment of two or three sub
// expressions, which combinations of basic types of the sub expressions
// typeCheck refuses. A combination is a number in base four with the index of
// the basic type of the first sub expression as its first digit.
//
// Most of what the search tries is such a fragment, and this lets it skip one
// without building it. The rules are not written out again here: typeCheck is
// asked about each fragment over sub expressions of each basic type that have
// every property. It only ever asks a sub expression for a property, never
// for the lack of one, so what it refuses of these it refuses for their basic
// types.
var mistyped = sync.OnceValue(func() map[string][]bool {
	var probes [len(basicTypes)]*AST
	for i := range probes {
		probes[i] = &AST{
			basicType: basicType(basicTypes[i : i+1]),
			props: properties{
				z: true, o: true, n: true, d: true, u: true,
			},
		}
	}

	numSubs := map[string]int{
		f_wrap_a: 1, f_wrap_s: 1, f_wrap_c: 1, f_wrap_d: 1,
		f_wrap_v: 1, f_wrap_j: 1, f_wrap_n: 1,
		f_and_v: 2, f_and_b: 2, f_or_b: 2, f_or_c: 2, f_or_d: 2,
		f_or_i: 2, f_andor: 3,
	}

	refused := make(map[string][]bool, len(numSubs))
	for identifier, n := range numSubs {
		refused[identifier] = make([]bool, 1<<(2*n))
		for combination := range refused[identifier] {
			args := make([]*AST, n)
			for i := range args {
				digit := combination >> (2 * (n - 1 - i)) & 3
				args[i] = probes[digit]
			}

			_, err := typeCheck(&AST{
				identifier: identifier,
				args:       args,
			})
			refused[identifier][combination] = err != nil
		}
	}

	return refused
})

// fragment returns the analyzed fragment with the given identifier and
// arguments, or nil if the arguments do not have the types the fragment
// requires, if it is malleable or not allowed in the context, or if its script
// or its satisfaction exceeds a resource limit of the context. These are the
// fragments rust-miniscript leaves out of its search.
//
// It also returns whether rust-miniscript builds the fragment, which it does
// before it checks most of that, and which matters to the search (see add).
// It builds every fragment whose arguments have the types it requires. A
// thresh it builds with Miniscript::from_ast, which at 698b97f also refuses
// one whose script is larger than the context allows, outside Tapscript, and
// one that nests more than 402 levels deep. The depth is left to the Parse at
// the end, which takes no expression that holds such a thresh.
//
// The fragment is analyzed by the passes ParseInsane runs, which only read
// what they computed for the arguments. The time locks are left out, since a
// policy that mixes them is refused before the search.
func (c *compiler) fragment(identifier string, args ...*AST) (*AST, bool) {
	if refused, ok := mistyped()[identifier]; ok {
		combination := 0
		for _, arg := range args {
			combination = combination<<2 | strings.IndexByte(
				basicTypes, arg.basicType[0],
			)
		}
		if refused[combination] {
			return nil, false
		}
	}

	node := &AST{ctx: c.ctx, identifier: identifier, args: args}
	if _, err := typeCheck(node); err != nil {
		return nil, false
	}
	if identifier == f_thresh && c.ctx != P2TR {
		_, err := computeScriptLen(node)
		if err != nil || node.scriptLen > c.ctx.maxScriptSize() {
			return nil, false
		}
	}

	for _, pass := range typePasses {
		if _, err := pass(node); err != nil {
			return nil, true
		}
	}
	if !node.props.m {
		return nil, true
	}

	// In Tapscript the d: wrapper is unit, which rust-miniscript's types
	// do not know, so it refuses to parse an expression that depends on
	// it. The compiler does not depend on it either: what it returns is
	// then valid there as well, at the cost of a byte in a few policies.
	if identifier == f_wrap_d {
		node.props.u = false
	}

	for _, pass := range sizePasses {
		if _, err := pass(node); err != nil {
			return nil, true
		}
	}
	if node.validSatisfactions() != nil {
		return nil, true
	}

	return node, true
}

// leaf returns the candidate for a fragment that has no sub expression, which
// rust-miniscript always builds, or one without a node if the fragment is not
// a candidate. Its costs are the sizes of the one satisfaction and the one
// dissatisfaction it has, as the analysis computes them.
func (c *compiler) leaf(identifier string, args ...*AST) candidate {
	node, _ := c.fragment(identifier, args...)
	if node == nil {
		return candidate{}
	}

	return newCandidate(
		node, float64(node.satSize.sat.size),
		float64(node.satSize.dsat.size),
	)
}

// newCandidate returns the candidate for an analyzed fragment and its costs.
func newCandidate(node *AST, satCost, dissatCost float64) candidate {
	key := keyOf(node)

	return candidate{
		node:       node,
		key:        key,
		rank:       key.rank(),
		satCost:    satCost,
		dissatCost: dissatCost,
	}
}

// wrappers are the wrappers the compiler tries around every candidate, in the
// order rust-miniscript tries them.
var wrappers = [...]string{
	f_wrap_c, f_wrap_d, f_wrap_l, f_wrap_u, f_wrap_v, f_wrap_j, f_wrap_t,
	f_wrap_s, f_wrap_a, f_wrap_n,
}

// wrap returns the candidate for the given wrapper around x, if the wrapper
// takes a fragment of that type.
func (c *compiler) wrap(wrapper string, x candidate) (candidate, bool) {
	var (
		node       *AST
		satCost    = x.satCost
		dissatCost = x.dissatCost
	)
	switch wrapper {
	case f_wrap_d:
		// A 1 before the satisfaction of X, or a 0 on its own.
		node, _ = c.fragment(wrapper, x.node)
		satCost, dissatCost = 2+x.satCost, 1

	case f_wrap_j:
		// Dissatisfied by a 0.
		node, _ = c.fragment(wrapper, x.node)
		dissatCost = 1

	case f_wrap_l:
		// l:X is or_i(0,X): a 0 picks the branch of X, and a 1 the
		// branch that fails.
		node, _ = c.fragment(f_or_i, c.zero.node, x.node)
		satCost, dissatCost = 1+x.satCost, 2

	case f_wrap_u:
		// u:X is or_i(X,0), with the branches the other way around.
		node, _ = c.fragment(f_or_i, x.node, c.zero.node)
		satCost, dissatCost = 2+x.satCost, 1

	case f_wrap_t:
		// t:X is and_v(X,1).
		node, _ = c.fragment(f_and_v, x.node, c.one.node)

	default:
		// The a:, c:, n:, s: and v: wrappers take the witness of X.
		node, _ = c.fragment(wrapper, x.node)
	}
	if node == nil {
		return candidate{}, false
	}

	return newCandidate(node, satCost, dissatCost), true
}

// insertClosure puts a candidate into the set, and then every chain of
// wrappers around it that earns a place there.
func (c *compiler) insertClosure(set *candidateSet, cand candidate) {
	if !set.insert(cand) {
		return
	}

	queue := []candidate{cand}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		for _, wrapper := range wrappers {
			wrapped, ok := c.wrap(wrapper, current)
			if ok && set.insert(wrapped) {
				queue = append(queue, wrapped)
			}
		}
	}
}

// add takes a fragment of the policy that rust-miniscript builds, and puts it
// into the set of the policy with its wrappers if it is a candidate, which a
// candidate without a node is not.
//
// A set that expects the policy to be dissatisfied also gets the wrappers of
// the candidates of the set that does not, whether the fragment is a candidate
// or not. A wrapper such as l: brings a dissatisfaction of its own, and what
// it wraps is best compiled as if nothing ever dissatisfied it.
// rust-miniscript wraps these again for every fragment it builds. Once they
// have been through insert, though, a candidate that fits wherever they do and
// costs no more stays in the set, whatever goes into it afterwards, so
// wrapping them along with the first fragment gives the same set. That is how
// a set gets candidates when no fragment of the policy fits the context under
// its probabilities, as in or(1@thresh(2,pk(A),...,pk(U)),9@pk(Z)) in P2WSH,
// where the 21 keys of the thresh need too many ops when they are compiled to
// be dissatisfied most of the time.
func (c *compiler) add(p *concretePolicy, set *candidateSet,
	cand candidate) error {

	if cand.node != nil {
		c.insertClosure(set, cand)
	}

	if !set.dissatProb.valid || set.wrapped {
		return nil
	}
	set.wrapped = true

	base, err := c.candidates(p, set.satProb, optProb{})
	if err != nil {
		return err
	}
	for _, wrapper := range wrappers {
		for _, x := range base.elems {
			if wrapped, ok := c.wrap(wrapper, x); ok {
				c.insertClosure(set, wrapped)
			}
		}
	}

	return nil
}

// candidates returns the candidates of a policy that is satisfied with
// probability satProb and dissatisfied with probability dissatProb. It is an
// error for the policy to have none.
func (c *compiler) candidates(p *concretePolicy, satProb float64,
	dissatProb optProb) (*candidateSet, error) {

	key := cacheKey{policy: p, satProb: satProb, dissatProb: dissatProb}
	if entry, ok := c.cache[key]; ok {
		return entry.set, entry.err
	}
	if c.sets >= c.maxSets {
		return nil, fmt.Errorf("policy is too complex to compile: "+
			"the search for its miniscript needs more than %d "+
			"sets of candidates", c.maxSets)
	}
	c.sets++

	set, err := c.compile(p, satProb, dissatProb)
	if err == nil && len(set.elems) == 0 {
		err = c.errNoFit()
	}
	if err != nil {
		set = nil
	}
	c.cache[key] = cacheEntry{set: set, err: err}

	return set, err
}

// compile finds the candidates of a policy, from the fragment of a policy
// that has no sub policy, and from the candidates of the sub policies of one
// that has.
func (c *compiler) compile(p *concretePolicy, satProb float64,
	dissatProb optProb) (*candidateSet, error) {

	set := &candidateSet{satProb: satProb, dissatProb: dissatProb}

	switch p.fragment {
	case f_pk:
		// A key by its hash is a candidate too: a larger witness for
		// a smaller script, which pays off in a branch that is rarely
		// taken.
		for _, identifier := range []string{f_pk_h, f_pk_k} {
			cand := c.leaf(identifier, p.leaf.args...)
			if err := c.add(p, set, cand); err != nil {
				return nil, err
			}
		}

		return set, nil

	case policyAnd:
		return set, c.compileAnd(p, set)

	case policyOr:
		return set, c.compileOr(p, set)

	case f_thresh:
		// A threshold that needs every sub policy is compiled as the
		// and of them, which rust-miniscript also returns for it, but
		// only once it has built the thresh fragment as for any other
		// threshold. It fails where that finds no candidate, as for a
		// sub policy with no expression the fragment takes within the
		// limits of the context, and so refuses a few policies that
		// compile here.
		if p.k == len(p.subs) {
			return c.candidates(c.chain(p), satProb, dissatProb)
		}

		return set, c.compileThresh(p, set)

	default:
		// A time lock or a hash.
		return set, c.add(p, set, c.leaf(p.fragment, p.leaf.args...))
	}
}

// chain returns the policy and(and(X1,X2),...,Xn) for a thresh(n,X1,...,Xn).
func (c *compiler) chain(p *concretePolicy) *concretePolicy {
	if chain, ok := c.chains[p]; ok {
		return chain
	}

	chain := p.subs[0]
	for _, sub := range p.subs[1:] {
		chain = &concretePolicy{
			fragment: policyAnd,
			subs:     []*concretePolicy{chain, sub},
		}
	}
	c.chains[p] = chain

	return chain
}

// combine adds to the set of the policy the fragment build makes of every pair
// of a candidate of left and one of right, if rust-miniscript builds it.
func (c *compiler) combine(p *concretePolicy, set *candidateSet,
	left, right *candidateSet,
	build func(l, r candidate) (candidate, bool)) error {

	for _, l := range left.elems {
		for _, r := range right.elems {
			cand, built := build(l, r)
			if !built {
				continue
			}
			if err := c.add(p, set, cand); err != nil {
				return err
			}
		}
	}

	return nil
}

// compileAnd finds the candidates of an and: and_b and and_v with the sub
// policies in either order, and and_n, which is andor(X,Y,0).
func (c *compiler) compileAnd(p *concretePolicy, set *candidateSet) error {
	satProb, dissatProb := set.satProb, set.dissatProb

	left, err := c.candidates(p.subs[0], satProb, dissatProb)
	if err != nil {
		return err
	}
	right, err := c.candidates(p.subs[1], satProb, dissatProb)
	if err != nil {
		return err
	}

	// The Y of an and_n only runs once X is satisfied, so nothing
	// dissatisfies it.
	rightSat, err := c.candidates(p.subs[1], satProb, optProb{})
	if err != nil {
		return err
	}
	leftSat, err := c.candidates(p.subs[0], satProb, optProb{})
	if err != nil {
		return err
	}

	andB := func(l, r candidate) (candidate, bool) {
		return c.and(f_and_b, l, r)
	}
	andV := func(l, r candidate) (candidate, bool) {
		return c.and(f_and_v, l, r)
	}
	andN := func(l, r candidate) (candidate, bool) {
		return c.andOr(l, r, c.zero, 1, 0)
	}

	// Each order has a loop of its own, so that of two expressions that
	// cost the same, the one with the sub policies in the order they are
	// written in goes in first and stays.
	steps := []struct {
		left, right *candidateSet
		build       func(l, r candidate) (candidate, bool)
	}{
		{left, right, andB},
		{right, left, andB},
		{left, right, andV},
		{right, left, andV},
		{left, rightSat, andN},
		{right, leftSat, andN},
	}
	for _, step := range steps {
		err := c.combine(p, set, step.left, step.right, step.build)
		if err != nil {
			return err
		}
	}

	return nil
}

// and returns the candidate for and_b(l,r) or and_v(l,r), and whether
// rust-miniscript builds the fragment, as fragment does. Both are satisfied by
// satisfying both arguments. Only and_b can be dissatisfied, by dissatisfying
// both.
func (c *compiler) and(identifier string, l, r candidate) (candidate, bool) {
	node, built := c.fragment(identifier, l.node, r.node)
	if node == nil {
		return candidate{}, built
	}

	return newCandidate(
		node, l.satCost+r.satCost, l.dissatCost+r.dissatCost,
	), true
}

// andOr returns the candidate for andor(x,y,z), where a spend satisfies x and
// y with probability xyProb and z with probability zProb, and whether
// rust-miniscript builds the fragment. To satisfy z a spend has to dissatisfy
// x first, as it has to dissatisfy the whole fragment.
func (c *compiler) andOr(x, y, z candidate, xyProb,
	zProb float64) (candidate, bool) {

	node, built := c.fragment(f_andor, x.node, y.node, z.node)
	if node == nil {
		return candidate{}, built
	}

	satCost := float64(xyProb*(x.satCost+y.satCost)) +
		float64(zProb*(x.dissatCost+z.satCost))

	return newCandidate(node, satCost, x.dissatCost+z.dissatCost), true
}

// or returns the candidate for one of the or fragments with the arguments l
// and r, where a spend satisfies l with probability lProb and r with
// probability rProb, and whether rust-miniscript builds the fragment.
func (c *compiler) or(identifier string, l, r candidate, lProb,
	rProb float64) (candidate, bool) {

	node, built := c.fragment(identifier, l.node, r.node)
	if node == nil {
		return candidate{}, built
	}

	var satCost, dissatCost float64
	switch identifier {
	case f_or_b:
		// Both arguments run, so the one that is not satisfied is
		// dissatisfied.
		satCost = float64(lProb*(l.satCost+r.dissatCost)) +
			float64(rProb*(r.satCost+l.dissatCost))
		dissatCost = l.dissatCost + r.dissatCost

	case f_or_c, f_or_d:
		// The second argument only runs if the first one is
		// dissatisfied. or_c cannot be dissatisfied itself.
		satCost = float64(lProb*l.satCost) +
			float64(rProb*(r.satCost+l.dissatCost))
		dissatCost = l.dissatCost + r.dissatCost

	case f_or_i:
		// The witness picks the argument that runs, with a 1 for the
		// first and a 0 for the second, which is a byte shorter.
		satCost = float64(lProb*(2+l.satCost)) +
			float64(rProb*(1+r.satCost))

		// It is dissatisfied through either argument that can be,
		// the cheaper one if both can.
		lDissat, rDissat := 2+l.dissatCost, 1+r.dissatCost
		switch {
		case l.node.props.d && r.node.props.d:
			dissatCost = min(lDissat, rDissat)

		case l.node.props.d:
			dissatCost = lDissat

		default:
			dissatCost = rDissat
		}
	}

	return newCandidate(node, satCost, dissatCost), true
}

// compileOr finds the candidates of an or: andor where a branch is an and, and
// each of the four or fragments with the branches in either order.
func (c *compiler) compileOr(p *concretePolicy, set *candidateSet) error {
	satProb, dissatProb := set.satProb, set.dissatProb

	// How often a spend goes through each branch.
	total := float64(p.weights[0] + p.weights[1])
	probs := [2]float64{
		float64(p.weights[0]) / total, float64(p.weights[1]) / total,
	}

	// A branch that is dissatisfied when the whole or is, or when the
	// other branch is the one satisfied, or both.
	whenOther := func(branch int) optProb {
		return someProb(float64(probs[1-branch] * satProb))
	}
	whenEither := func(branch int) optProb {
		return someProb(
			dissatProb.value + float64(probs[1-branch]*satProb),
		)
	}

	// or(and(X,Y),Z) can be andor(X,Y,Z), with X and Y in either order.
	for branch, sub := range p.subs {
		if sub.fragment != policyAnd {
			continue
		}
		branchProb, otherProb := probs[branch], probs[1-branch]
		andProb := float64(branchProb * satProb)

		var first, second [2]*candidateSet
		for i, arg := range sub.subs {
			var err error
			first[i], err = c.candidates(
				arg, andProb, whenEither(branch),
			)
			if err != nil {
				return err
			}
			second[i], err = c.candidates(arg, andProb, optProb{})
			if err != nil {
				return err
			}
		}
		other, err := c.candidates(
			p.subs[1-branch], float64(otherProb*satProb),
			dissatProb,
		)
		if err != nil {
			return err
		}

		for i := range sub.subs {
			for _, x := range first[i].elems {
				build := func(y, z candidate) (candidate,
					bool) {

					return c.andOr(
						x, y, z, branchProb, otherProb,
					)
				}
				err := c.combine(
					p, set, second[1-i], other, build,
				)
				if err != nil {
					return err
				}
			}
		}
	}

	// The candidates of each branch, for each of the ways an or fragment
	// may leave its argument: dissatisfied whenever it is not the one
	// satisfied, dissatisfied only when the other branch is satisfied,
	// dissatisfied only when the whole or is, and never dissatisfied.
	const (
		either = iota
		other
		whole
		never
	)
	var sets [2][4]*candidateSet
	for branch, sub := range p.subs {
		branchProb := float64(probs[branch] * satProb)
		dissatProbs := [4]optProb{
			either: whenEither(branch),
			other:  whenOther(branch),
			whole:  dissatProb,
			never:  {},
		}
		for i, prob := range dissatProbs {
			var err error
			sets[branch][i], err = c.candidates(
				sub, branchProb, prob,
			)
			if err != nil {
				return err
			}
		}
	}

	steps := []struct {
		identifier  string
		left, right int
	}{
		{f_or_b, either, either},
		{f_or_d, either, whole},
		{f_or_c, other, never},
		{f_or_i, whole, never},
		{f_or_i, never, whole},
	}
	for _, step := range steps {
		// The branches in the order they are written in, and then the
		// other way around.
		for first := range p.subs {
			second := 1 - first
			build := func(l, r candidate) (candidate, bool) {
				return c.or(
					step.identifier, l, r, probs[first],
					probs[second],
				)
			}
			err := c.combine(
				p, set, sets[first][step.left],
				sets[second][step.right], build,
			)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// compileThresh finds the candidates of a thresh that does not need all of its
// sub policies: the thresh fragment, and multi or multi_a if every sub policy
// is a key.
func (c *compiler) compileThresh(p *concretePolicy, set *candidateSet) error {
	k, n := p.k, len(p.subs)
	kOverN := float64(k) / float64(n)

	// A spend satisfies k of the n sub policies and dissatisfies the
	// rest, and the whole thresh may be dissatisfied as well.
	subSat := float64(set.satProb * kOverN)
	subDissat := someProb(
		set.dissatProb.value + float64((1-kOverN)*set.satProb),
	)

	// The first sub expression of a thresh is of type B and the others of
	// type W. Each has to leave a 0 or a 1 for the script to add up, and
	// a single way of leaving the 0.
	summand := func(base basicType) func(candidate) bool {
		return func(cand candidate) bool {
			return cand.key.base == base && cand.key.u &&
				cand.key.dissat == dissatUnique
		}
	}

	var (
		bs      = make([]candidate, n)
		ws      = make([]candidate, n)
		first   = 0
		minDiff = math.Inf(1)
	)
	for i, sub := range p.subs {
		subSet, err := c.candidates(sub, subSat, subDissat)
		if err != nil {
			return err
		}

		var okB, okW bool
		bs[i], okB = subSet.best(summand(typeB))
		ws[i], okW = subSet.best(summand(typeW))
		if !okB || !okW {
			return c.errNoFit()
		}

		// The sub policy that gains the most from being the B one
		// goes first.
		if diff := bs[i].cost - ws[i].cost; diff < minDiff {
			first, minDiff = i, diff
		}
	}

	// The first sub policy trades places with the one that goes first.
	subs := slices.Clone(ws)
	subs[first] = ws[0]
	subs[0] = bs[first]

	threshold := &AST{identifier: strconv.Itoa(k), num: uint64(k)}
	args := []*AST{threshold}
	var satCost, dissatCost float64
	for _, sub := range subs {
		args = append(args, sub.node)
		satCost += sub.satCost
		dissatCost += sub.dissatCost
	}
	if node, built := c.fragment(f_thresh, args...); built {
		var cand candidate
		if node != nil {
			// On average k of the sub expressions are satisfied and
			// the others dissatisfied.
			satCost = float64(satCost*kOverN) +
				float64(dissatCost*(1-kOverN))
			cand = newCandidate(node, satCost, dissatCost)
		}
		if err := c.add(p, set, cand); err != nil {
			return err
		}
	}

	// A threshold of keys is also the multisig of the context, if that
	// takes as many keys.
	keys := []*AST{threshold}
	for _, sub := range p.subs {
		if sub.fragment != f_pk {
			return nil
		}
		keys = append(keys, sub.leaf.args[0])
	}
	if n > c.ctx.maxMultiKeys() {
		return nil
	}

	identifier := f_multi
	if c.ctx == P2TR {
		identifier = f_multi_a
	}

	return c.add(p, set, c.leaf(identifier, keys...))
}
