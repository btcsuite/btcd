package shrincs

import (
	"errors"
	"math"
	"math/bits"
)

// A layout is a prefix code over its leaves: the path from the root to a
// leaf is a codeword, and a stateful signature grows by n bytes for each
// level of its leaf. When a signer can say how likely each state counter is
// to be used, or to be the one whose signature reaches the chain, the layout
// with the smallest expected signature is the Huffman code of those weights.
// Huffman builds it, so a caller states the weights rather than working out
// a shape and writing it with Join by hand.

// ErrInvalidWeights is returned by Huffman for weights it cannot lay out.
var ErrInvalidWeights = errors.New("shrincs: invalid Huffman weights")

// huffmanMaxDepth is the deepest leaf Huffman places. A leaf under a right
// child needs an index as wide as its depth, and Join limits that index to 32
// bits, so a tree no deeper than this can take any shape.
const huffmanMaxDepth = fxmssIndexBits

// MaxHuffmanWeightSum bounds the sum of the weights Huffman accepts. The
// length-limited search below forms packages that hold at most one copy of
// each leaf per level, so a package weighs at most huffmanMaxDepth times the
// sum, and this bound keeps every package weight within 64 bits.
const MaxHuffmanWeightSum = math.MaxUint64 / huffmanMaxDepth

// Huffman returns the layout whose expected authentication path is shortest
// when state counter i is used with relative weight weights[i]. It holds one
// leaf per weight, so its last state counter is len(weights)-1. Among all
// layouts with that many leaves and no leaf deeper than 32, none has a
// smaller sum of weights[i] times the depth of counter i's leaf. A deeper
// layout can do better only for weights so skewed that some leaf would sit
// below level 32, such as weights that halve from one counter to the next
// over more than 32 counters; Unbalanced is the layout for those.
//
// The weights must not increase from one counter to the next, so that
// earlier counters get leaves at least as shallow as later ones. That is the
// natural order for a key whose counters are used in turn, where weights[i]
// can be the chance that the key signs more than i times. A layout whose
// heavy leaves come late, such as one for a channel whose closing signature
// is likely but uses the last counters, is built by joining a Huffman layout
// for the late leaves to the right of one for the early leaves.
//
// The cost minimized is the authentication path, n bytes a level. The leaf
// index adds a further byte for every eight levels, which the code does not
// weigh. Zero weights are allowed; their leaves still exist and go deepest.
//
// The result depends on the weights alone, so the same weights give the
// same layout and, with the same seed, the same key. Weights equal across
// 2^d counters give Balanced(d). Huffman fails with ErrInvalidWeights for
// fewer than two or more than 2^32 weights, increasing weights, or a sum
// above MaxHuffmanWeightSum. It fails with ErrInvalidStructure if the
// layout's encoding would be longer than MaxTreeEncodingSize.
func Huffman(weights []uint64) (Tree, error) {
	if len(weights) < 2 || uint64(len(weights)) > 1<<huffmanMaxDepth {
		return Tree{}, ErrInvalidWeights
	}

	var sum uint64
	for i, w := range weights {
		if i > 0 && w > weights[i-1] {
			return Tree{}, ErrInvalidWeights
		}

		// Each weight is at most the one before, which passed this
		// bound, so the sum cannot wrap before it is checked.
		sum += w
		if sum > MaxHuffmanWeightSum {
			return Tree{}, ErrInvalidWeights
		}
	}

	limit := min(len(weights)-1, huffmanMaxDepth)

	return canonicalTree(huffmanDepths(weights, limit), 0)
}

// huffmanDepths returns the depth of each counter's leaf in an optimal code
// for weights, which do not increase, with no leaf deeper than limit. There
// must be at least two weights and no more than 2^limit, and limit must be
// at most huffmanMaxDepth. The depths do not decrease and satisfy Kraft's
// inequality with equality.
//
// It runs the package-merge algorithm of Larmore and Hirschberg. Each leaf is
// a coin at every level from 1 to the limit, worth 2^-level and costing its
// weight; the cheapest set of coins worth n-1 gives each leaf a depth equal
// to the number of its coins in the set. With a limit of n-1 levels no limit
// binds and the result is a Huffman code.
func huffmanDepths(weights []uint64, limit int) []uint8 {
	n := len(weights)

	// The algorithm wants the cheapest leaves first, which is the
	// counters in reverse.
	leaves := make([]uint64, n)
	for i, w := range weights {
		leaves[n-1-i] = w
	}

	// The list at the deepest level holds the leaves alone. Each level
	// above merges the leaves with packages, each the sum of two
	// neighbours in the list below. isLeaf[level] marks which items of
	// that level's list are leaves, which is all the backward pass needs.
	isLeaf := make([][]uint64, limit)
	list := leaves
	for level := limit - 1; level >= 1; level-- {
		packages := len(list) / 2
		merged := make([]uint64, 0, n+packages)
		marks := make([]uint64, (n+packages+63)/64)

		i, j := 0, 0
		for i < n || j < packages {
			pkg := uint64(0)
			if j < packages {
				pkg = list[2*j] + list[2*j+1]
			}

			// A tie goes to the leaf. Any fixed rule gives an
			// optimal code, and fixing one makes the layout a
			// function of the weights alone.
			if j == packages || (i < n && leaves[i] <= pkg) {
				pos := len(merged)
				marks[pos/64] |= 1 << (pos % 64)
				merged = append(merged, leaves[i])
				i++

				continue
			}

			merged = append(merged, pkg)
			j++
		}

		isLeaf[level] = marks
		list = merged
	}

	// The solution is the cheapest 2n-2 items at the top level. Within
	// any level the leaves it takes are the cheapest ones, so each level
	// is summed up by how many it takes, and the packages it takes are
	// the first ones, which unpack into twice as many items below.
	// levelsTaking[c] counts the levels that take exactly c leaves.
	levelsTaking := make([]int, n+1)
	take := 2*n - 2
	for level := 1; level < limit; level++ {
		leafCount := countMarks(isLeaf[level], take)
		levelsTaking[leafCount]++
		take = 2 * (take - leafCount)
	}
	levelsTaking[take]++

	// A leaf's depth is the number of levels that take it, and the j-th
	// cheapest leaf is taken by every level that takes more than j.
	depths := make([]uint8, n)
	levels := 0
	for j := n - 1; j >= 0; j-- {
		levels += levelsTaking[j+1]
		depths[n-1-j] = uint8(levels)
	}

	return depths
}

// countMarks returns how many of the first k bits of marks are set.
func countMarks(marks []uint64, k int) int {
	count := 0
	for i := 0; i < k/64; i++ {
		count += bits.OnesCount64(marks[i])
	}
	if rem := k % 64; rem != 0 {
		count += bits.OnesCount64(marks[k/64] & (1<<rem - 1))
	}

	return count
}

// canonicalTree returns the layout whose leaves, in counter order, sit at
// depths, measured from the root of the whole tree, for a subtree whose root
// sits at level. The depths do not decrease, none exceeds huffmanMaxDepth,
// and their Kraft sum is exactly that of one node at level, which
// huffmanDepths guarantees.
//
// Equal depths fill a complete subtree and become one Balanced tree.
// Otherwise the leaves split where the left half's Kraft sum is half the
// node's: the terms do not grow, so each partial sum is a multiple of the
// next term and the running sum lands on the half exactly.
func canonicalTree(depths []uint8, level uint8) (Tree, error) {
	if len(depths) == 1 {
		return Tree{}, nil
	}
	if depths[0] == depths[len(depths)-1] {
		return Balanced(depths[0] - level)
	}

	// Kraft terms are counted in units of 2^-huffmanMaxDepth, so a leaf
	// at depth d weighs 2^(huffmanMaxDepth-d). Every depth here is deeper
	// than level, so no term or partial sum reaches 2^32.
	half := uint64(1) << (huffmanMaxDepth - 1 - level)
	var sum uint64
	mid := 0
	for sum < half {
		sum += 1 << (huffmanMaxDepth - depths[mid])
		mid++
	}

	left, err := canonicalTree(depths[:mid], level+1)
	if err != nil {
		return Tree{}, err
	}
	right, err := canonicalTree(depths[mid:], level+1)
	if err != nil {
		return Tree{}, err
	}

	return Join(left, right)
}
