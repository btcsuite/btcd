package miniscript

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// The two policy fragments that are not miniscript fragments. The
	// others, pk, after, older, the four hashes and thresh, are written
	// like the miniscript fragments of the same name.

	policyAnd = "and" // and(X,Y)
	policyOr  = "or"  // or([n@]X,[m@]Y)
)

// concretePolicy is a spending policy the way CompilePolicy reads it: a
// condition on a key, a time lock or a hash preimage, or a combination of sub
// policies. Unlike Policy, the abstract policy Lift returns, it keeps the and,
// or and thresh it was written with and the weights of the two branches of an
// or, which is what the compiler works from. It mirrors rust-miniscript's
// concrete policy.
type concretePolicy struct {
	// fragment is the name of the policy fragment: pk, after, older,
	// sha256, hash256, ripemd160, hash160, and, or, or thresh.
	fragment string

	// leaf is the miniscript fragment of a policy without sub policies,
	// which is written the same way in both notations. Its argument has
	// been checked the way Parse checks it.
	leaf *AST

	// k is the threshold of a thresh.
	k int

	// subs are the sub policies of an and, an or or a thresh.
	subs []*concretePolicy

	// weights are the relative odds of each sub policy of an or being the
	// one a spend satisfies.
	weights [2]uint64
}

// parsePolicy parses a policy written in the notation CompilePolicy documents.
// The context only decides what the miniscript fragments the leaves are kept
// as get compiled for.
func parsePolicy(policy string, ctx Context) (*concretePolicy, error) {
	// A policy is written in the notation of a miniscript expression, a
	// name followed by arguments in parentheses, so the parser of that
	// notation reads it into the tree it reads an expression into.
	root, err := createAST(policy, ctx)
	if err != nil {
		return nil, err
	}

	// A weight is read as part of the name of its branch, and
	// checkNestingDepth takes the arguments of a name it does not know for
	// sub expressions, the key of 1@pk(A) among them. Without the weights
	// a policy nests as deep as its parentheses do, which is the depth
	// rust-miniscript checks.
	weights, err := cutWeights(root)
	if err != nil {
		return nil, err
	}

	// Like the tree passes of an expression, newConcretePolicy recurses
	// once per level. So does the compiler, except through the and it
	// makes of a thresh that needs all of its sub policies, a level per
	// sub policy, which the limit on the work of its search bounds.
	if err := checkNestingDepth(root); err != nil {
		return nil, err
	}

	return newConcretePolicy(root, weights)
}

// newConcretePolicy turns a node of the tree createAST builds into a policy,
// checking the name and the arguments of every fragment. weights are those of
// the branches of the ors, which cutWeights has cut off their names.
func newConcretePolicy(node *AST,
	weights map[*AST]uint64) (*concretePolicy, error) {

	// createAST takes what precedes a colon for the wrappers of a
	// fragment, and a policy has none.
	if node.wrappers != "" {
		return nil, fmt.Errorf("policy fragment %s must not have "+
			"wrappers, got %q", node.identifier, node.wrappers)
	}

	p := &concretePolicy{fragment: node.identifier}

	var subs []*AST
	switch node.identifier {
	case f_pk, f_sha256, f_hash256, f_ripemd160, f_hash160:
		// The same fragment in an expression, so argCheck checks its
		// argument the way it does for Parse.
		if _, err := argCheck(node); err != nil {
			return nil, err
		}
		p.leaf = node

	case f_after, f_older:
		if _, err := argCheck(node); err != nil {
			return nil, err
		}

		// What kind of time lock it is, for the check that a policy
		// does not mix the two kinds.
		if _, err := computeTimelocks(node); err != nil {
			return nil, err
		}
		p.leaf = node

	case f_thresh:
		// argCheck checks the threshold and that at least one sub
		// policy follows it.
		if _, err := argCheck(node); err != nil {
			return nil, err
		}
		p.k = int(node.args[0].num)
		subs = node.args[1:]

	case policyAnd, policyOr:
		if len(node.args) != 2 {
			return nil, fmt.Errorf("%s expects 2 arguments, got %d",
				node.identifier, len(node.args))
		}
		subs = node.args

	default:
		return nil, fmt.Errorf("unrecognized policy fragment: %s",
			node.identifier)
	}

	for i, arg := range subs {
		if node.identifier == policyOr {
			p.weights[i] = weights[arg]
		}

		sub, err := newConcretePolicy(arg, weights)
		if err != nil {
			return nil, err
		}
		p.subs = append(p.subs, sub)
	}

	return p, nil
}

// cutWeights cuts the weight off the name of every branch of every or in the
// tree, with cutWeight, and returns the weights by branch. It runs before the
// depth of the tree is checked, so like checkNestingDepth it walks the tree
// with an explicit stack.
func cutWeights(root *AST) (map[*AST]uint64, error) {
	weights := make(map[*AST]uint64)
	stack := []*AST{root}
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		// A branch is visited after its weight is cut, so a branch
		// that is an or is known by its name by then.
		for _, arg := range node.args {
			if node.identifier == policyOr {
				weight, err := cutWeight(arg)
				if err != nil {
					return nil, err
				}
				weights[arg] = weight
			}
			stack = append(stack, arg)
		}
	}

	return weights, nil
}

// cutWeight removes the weight a branch of an or may be written with, as in
// or(99@pk(A),1@pk(B)), from the name of the branch and returns it. A branch
// written without a weight has a weight of 1.
func cutWeight(branch *AST) (uint64, error) {
	// The weight is part of the token createAST reads the name from. An @
	// in the argument of a fragment, as in pk(@0), is in another token.
	weight, name, found := strings.Cut(branch.identifier, "@")
	if !found {
		return 1, nil
	}

	n, err := strconv.ParseUint(weight, 10, 32)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("the weight of a branch of an or must be "+
			"an integer from 1 to 2^32-1, but got: %s", weight)
	}
	branch.identifier = name

	return n, nil
}

// check returns an error for a policy that no miniscript is compiled for: one
// that repeats a key, one that asks for a time lock in blocks and one in
// seconds on the same spending path, one that can be satisfied without a
// signature, and one whose every miniscript is malleable. They are the checks
// rust-miniscript makes before it compiles a policy.
func (p *concretePolicy) check() error {
	// As in an expression, two uses of a key cannot be told apart by the
	// signature, so a policy that reads as needing two signatures could
	// be satisfied with one.
	seen := make(map[string]struct{})
	for _, key := range p.keys(nil) {
		if _, ok := seen[key]; ok {
			return fmt.Errorf("duplicate key %s", key)
		}
		seen[key] = struct{}{}
	}

	if p.timelocks().containsCombination {
		return errors.New(
			"policy contains a combination of height-based and " +
				"time-based time locks on a single spending " +
				"path",
		)
	}

	safe, nonMalleable := p.safety()
	if !safe {
		return errors.New(
			"policy can be satisfied without a signature",
		)
	}
	if !nonMalleable {
		return errors.New(
			"policy has no miniscript that is not malleable",
		)
	}

	return nil
}

// keys appends the key of every pk of the policy to out, in the order they are
// written.
func (p *concretePolicy) keys(out []string) []string {
	if p.fragment == f_pk {
		return append(out, p.leaf.args[0].identifier)
	}
	for _, sub := range p.subs {
		out = sub.keys(out)
	}

	return out
}

// timelocks returns the kinds of time lock satisfying the policy may involve,
// with containsCombination set if some spending path needs both a lock in
// blocks and one in seconds, which no transaction can meet.
func (p *concretePolicy) timelocks() timelockInfo {
	subs := make([]timelockInfo, len(p.subs))
	for i, sub := range p.subs {
		subs[i] = sub.timelocks()
	}

	switch p.fragment {
	case f_after, f_older:
		return p.leaf.timelock

	case policyAnd:
		return combineTimelocks(len(subs), subs...)

	case policyOr:
		return combineTimelocks(1, subs...)

	case f_thresh:
		return combineTimelocks(p.k, subs...)

	default:
		// A key or a hash involves no time lock.
		return timelockInfo{}
	}
}

// safety returns whether every way of satisfying the policy needs a signature,
// and whether the policy has a miniscript that is not malleable. Without a
// signature, anyone who sees a spend can make another one, and a policy with
// two alternatives of that kind lets a third party swap one for the other in a
// transaction that is not confirmed yet. It is rust-miniscript's
// is_safe_nonmalleable.
func (p *concretePolicy) safety() (bool, bool) {
	switch p.fragment {
	case f_pk:
		return true, true

	case policyAnd, policyOr, f_thresh:
		numSafe, numNonMalleable := 0, 0
		for _, sub := range p.subs {
			safe, nonMalleable := sub.safety()
			if safe {
				numSafe++
			}
			if nonMalleable {
				numNonMalleable++
			}
		}
		n := len(p.subs)
		allNonMalleable := numNonMalleable == n

		switch p.fragment {
		case policyAnd:
			return numSafe > 0, allNonMalleable

		case policyOr:
			return numSafe == n, allNonMalleable && numSafe > 0

		default:
			// A spend picks k sub policies. It gets a signature
			// if fewer than k of them do without one, and a third
			// party cannot pick another k if at most k do.
			unsafe := n - numSafe

			return unsafe < p.k, allNonMalleable && unsafe <= p.k
		}

	default:
		// A time lock or a hash preimage.
		return false, true
	}
}
