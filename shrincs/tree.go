package shrincs

import (
	"crypto/hmac"
	"crypto/sha256"
	"math/bits"
)

// The FXMSS verifier recomputes a root from one WOTS+C leaf, its position
// and an authentication path, and never learns where the other leaves are.
// A signer may therefore lay its leaves out in any binary tree. The
// specification prescribes two layouts, a balanced tree and a left-leaning
// unbalanced one, and leaves every other layout to the signer.
//
// Tree is the type of a layout. Its fields are unexported and its only
// constructors are Unbalanced, Balanced and Join, each of which either
// returns a layout the verifier can address or fails. Huffman builds its
// layouts with them. Every Tree value is therefore valid: no code that
// receives one needs to check it again, and a layout that cannot be signed
// for cannot be written down.

// treeKind says how a Tree places its leaves.
type treeKind uint8

const (
	// kindUnbalanced is the left-leaning tree of the specification, whose
	// right children are all leaves. At depth zero it is a single leaf.
	kindUnbalanced treeKind = 0

	// kindBalanced is the complete binary tree of the specification.
	kindBalanced treeKind = 1

	// kindJoin is a node whose two children are trees in their own right.
	// The specification does not prescribe it.
	kindJoin treeKind = 2
)

// MaxTreeEncodingSize bounds the serialized form of a Tree that ParseTree
// and ParsePrivateKey accept.
const MaxTreeEncodingSize = 4096

// Tree is the layout of a key's FXMSS tree: which positions hold WOTS+C
// leaves. The zero value is a single leaf, the same as Unbalanced(0).
//
// A Tree is immutable and may be copied and shared freely.
type Tree struct {
	kind treeKind

	// depth is the distance from the root of this tree to its deepest
	// leaf.
	depth uint8

	// size is the length in bytes of the tree's encoding, which Join
	// keeps within MaxTreeEncodingSize so that every key can be parsed
	// back from its serialized form.
	size uint16

	// last is the number of leaves minus one. Counting from zero lets a
	// balanced tree of depth 64 state its 2^64 leaves.
	last uint64

	// left and right are the children of a joined tree, and nil
	// otherwise.
	left, right *Tree
}

// Unbalanced returns the specification's left-leaning tree of the given
// depth. It holds depth+1 leaves: one at each depth from 1 to depth as a
// right child, and one more at the bottom left. State counters reach the
// shallowest leaf first, so the earliest signatures are the smallest.
// Unbalanced(0) is a single leaf. Every depth is valid.
func Unbalanced(depth uint8) Tree {
	return Tree{
		kind:  kindUnbalanced,
		depth: depth,
		size:  2,
		last:  uint64(depth),
	}
}

// Balanced returns the specification's complete binary tree of the given
// depth, which holds 2^depth leaves that all give signatures of one size. It
// fails with ErrInvalidStructure for a depth above BXMSSMaxDepth, where a
// leaf index would no longer fit in 64 bits.
func Balanced(depth uint8) (Tree, error) {
	if depth > BXMSSMaxDepth {
		return Tree{}, ErrInvalidStructure
	}

	// A shift by 64 yields zero in Go, so depth 64 gives the all-ones
	// count that stands for 2^64 leaves.
	return Tree{
		kind:  kindBalanced,
		depth: depth,
		size:  2,
		last:  1<<depth - 1,
	}, nil
}

// Join returns the tree whose root has left and right as its two subtrees,
// so every leaf of either sits one level deeper than it did. State counters
// run through the leaves of left first, in left's own order, and then
// through the leaves of right.
//
// Join is how a signer builds a layout the specification does not prescribe,
// such as a large balanced tree for routine signatures beside a few shallow
// leaves whose signatures are smaller. It fails with ErrInvalidStructure if
// the result would be deeper than FXMSSHeight, if a leaf under right would
// need an index wider than 64 bits, if the leaves would outnumber the state
// counters, or if the encoding of the result would be longer than
// MaxTreeEncodingSize.
//
// A key depends on how its layout was built and not only on where the
// leaves end up: Join(Balanced(1), x) and Join(Unbalanced(1), x) place
// their leaves identically and give different keys. Restoring a key from
// its seed needs the same expression, or the serialized layout.
func Join(left, right Tree) (Tree, error) {
	deepest := max(left.depth, right.depth)
	if deepest >= FXMSSHeight {
		return Tree{}, ErrInvalidStructure
	}

	// A leaf under left keeps its index, since the new step is a left
	// turn at the front of its path. A leaf under right gains a leading
	// one bit, so its whole path becomes significant.
	if right.depth >= fxmssIndexBits {
		return Tree{}, ErrInvalidStructure
	}
	last, carry := bits.Add64(left.last, right.last, 1)
	if carry != 0 {
		return Tree{}, ErrInvalidStructure
	}

	// The zero Tree is a single leaf and encodes as Unbalanced(0) does.
	size := 1 + int(max(left.size, 2)) + int(max(right.size, 2))
	if size > MaxTreeEncodingSize {
		return Tree{}, ErrInvalidStructure
	}

	return Tree{
		kind:  kindJoin,
		depth: deepest + 1,
		size:  uint16(size),
		last:  last,
		left:  &left,
		right: &right,
	}, nil
}

// Depth returns the distance from the root to the deepest leaf.
func (t Tree) Depth() uint8 {
	return t.depth
}

// Prescribed reports whether t is one of the two layouts the specification
// prescribes, which is every tree made by Unbalanced or Balanced alone.
func (t Tree) Prescribed() bool {
	return t.kind != kindJoin
}

// MaxStateCounter returns the last state counter that selects a stateful
// leaf, and false if the tree has no stateful leaves. A tree of depth zero
// has none: its only leaf would be the root itself, which no stateful
// signature can name. A signer must durably record exhaustion before signing
// with this counter.
func (t Tree) MaxStateCounter() (uint64, bool) {
	if t.depth == 0 {
		return 0, false
	}

	return t.last, true
}

// children returns the two subtrees below the root of t, which must be
// deeper than zero.
func (t *Tree) children() (Tree, Tree) {
	switch t.kind {
	case kindJoin:
		return *t.left, *t.right

	case kindBalanced:
		// The depth is at most BXMSSMaxDepth here, so this cannot
		// fail.
		child, _ := Balanced(t.depth - 1)
		return child, child

	default:
		return Unbalanced(t.depth - 1), Tree{}
	}
}

// Leaf names one WOTS+C leaf of a Tree by its position. Only Tree.Leaf makes
// one, so a Leaf always names a position that holds a leaf.
type Leaf struct {
	index uint64
	depth uint8
}

// Depth returns the distance from the root to the leaf, which is the number
// of nodes in the authentication path of a signature made with it.
func (l Leaf) Depth() uint8 {
	return l.depth
}

// Index returns the position of the leaf among the nodes at its depth,
// counted from the left.
func (l Leaf) Index() uint64 {
	return l.index
}

// SignatureSize returns the size in bytes of a stateful signature made with
// the leaf.
func (l Leaf) SignatureSize() int {
	return 1 + n + leafIndexSize(l.depth) + 2 + wotsCChainsSize +
		int(l.depth)*n
}

// Leaf returns the leaf that state counter ctr selects, and false when ctr
// selects none, in which case a signer falls back to the stateless path.
func (t Tree) Leaf(ctr uint64) (Leaf, bool) {
	last, ok := t.MaxStateCounter()
	if !ok || ctr > last {
		return Leaf{}, false
	}

	return t.leafAt(ctr, 0, 0), true
}

// leafAt returns the leaf that counter ctr selects within t, where the root
// of t sits at (index, depth) of the whole tree and ctr is at most t.last.
func (t *Tree) leafAt(ctr, index uint64, depth uint8) Leaf {
	switch t.kind {
	case kindJoin:
		if ctr <= t.left.last {
			return t.left.leafAt(ctr, index<<1, depth+1)
		}

		return t.right.leafAt(
			ctr-t.left.last-1, index<<1|1, depth+1,
		)

	case kindBalanced:
		return Leaf{index: index<<t.depth | ctr, depth: depth + t.depth}

	default:
		// The unbalanced tree hands out its right-hand leaves from
		// the root downwards, and finally the bottom-left leaf.
		if ctr == uint64(t.depth) {
			return Leaf{index: index << t.depth, depth: depth + t.depth}
		}

		return Leaf{
			index: index<<(ctr+1) | 1,
			depth: depth + uint8(ctr) + 1,
		}
	}
}

// Serialize returns the encoding of t: a kind byte, followed by a depth byte
// for an unbalanced (0) or balanced (1) tree, or by the encodings of the two
// subtrees for a joined tree (2). For a prescribed tree this is the
// specification's two-byte structure.
func (t Tree) Serialize() []byte {
	return t.appendTo(nil)
}

// appendTo appends the encoding of t to b.
func (t *Tree) appendTo(b []byte) []byte {
	if t.kind != kindJoin {
		return append(b, byte(t.kind), t.depth)
	}

	b = append(b, byte(kindJoin))
	b = t.left.appendTo(b)

	return t.right.appendTo(b)
}

// ParseTree parses the encoding Serialize produces. It fails with
// ErrInvalidStructure for an encoding longer than MaxTreeEncodingSize, one
// with trailing bytes, or one that describes a tree no constructor would
// return.
func ParseTree(b []byte) (Tree, error) {
	if len(b) > MaxTreeEncodingSize {
		return Tree{}, ErrInvalidStructure
	}

	t, rest, err := parseTree(b)
	if err != nil {
		return Tree{}, err
	}
	if len(rest) != 0 {
		return Tree{}, ErrInvalidStructure
	}

	return t, nil
}

// parseTree parses one tree from the front of b and returns what follows
// it. ParseTree bounds the input at MaxTreeEncodingSize, which bounds the
// depth of the recursion with it.
func parseTree(b []byte) (Tree, []byte, error) {
	if len(b) == 0 {
		return Tree{}, nil, ErrInvalidStructure
	}

	switch treeKind(b[0]) {
	case kindUnbalanced:
		if len(b) < 2 {
			return Tree{}, nil, ErrInvalidStructure
		}

		return Unbalanced(b[1]), b[2:], nil

	case kindBalanced:
		if len(b) < 2 {
			return Tree{}, nil, ErrInvalidStructure
		}
		t, err := Balanced(b[1])

		return t, b[2:], err

	case kindJoin:
		left, rest, err := parseTree(b[1:])
		if err != nil {
			return Tree{}, nil, err
		}
		right, rest, err := parseTree(rest)
		if err != nil {
			return Tree{}, nil, err
		}
		t, err := Join(left, right)

		return t, rest, err

	default:
		return Tree{}, nil, ErrInvalidStructure
	}
}

// Shape is the flag byte of the specification's two-byte FXMSS structure.
type Shape uint8

const (
	// ShapeUnbalanced is UXMSS, the layout Unbalanced returns.
	ShapeUnbalanced Shape = 0

	// ShapeBalanced is BXMSS, the layout Balanced returns.
	ShapeBalanced Shape = 1

	// ShapeCustom marks a key whose layout was made with Join. The
	// specification reserves every flag above ShapeBalanced, so a key
	// with this flag is an extension of this package: its serialized
	// secret key carries the tree encoding after the specification's 82
	// bytes, and another implementation will refuse to import it. Its
	// public key and its signatures are ordinary.
	ShapeCustom Shape = 0xff
)

// Structure is the specification's two-byte encoding of a layout, a shape
// flag and a depth, as a serialized secret key stores it. It is a wire form
// and may hold bytes that describe no tree; Tree turns it into a layout or
// fails.
type Structure struct {
	Shape Shape
	Depth uint8
}

// Tree returns the layout a prescribed structure describes. It fails with
// ErrInvalidStructure for a balanced structure deeper than BXMSSMaxDepth and
// for any shape but the two prescribed ones, ShapeCustom included: a custom
// layout is not determined by two bytes.
func (s Structure) Tree() (Tree, error) {
	switch s.Shape {
	case ShapeUnbalanced:
		return Unbalanced(s.Depth), nil

	case ShapeBalanced:
		return Balanced(s.Depth)

	default:
		return Tree{}, ErrInvalidStructure
	}
}

// Structure returns the two bytes a serialized secret key stores for t: the
// specification's structure for a prescribed tree, and ShapeCustom with the
// tree's depth for a joined one.
func (t Tree) Structure() Structure {
	if t.kind == kindJoin {
		return Structure{Shape: ShapeCustom, Depth: t.depth}
	}

	return Structure{Shape: Shape(t.kind), Depth: t.depth}
}

// leafSecret is what the WOTS+C secret chain values of a key are derived
// from: a seed, and the structure bytes the specification puts in the PRF
// address so that one seed used with two layouts gives unrelated leaves.
type leafSecret struct {
	seed      node
	structure Structure
}

// customSeedLabel separates the derivation of a custom tree's leaf seed from
// every other use of sk_seed.
const customSeedLabel = "SHRINCS custom FXMSS tree"

// newLeafSecret returns the leaf secret of a key with seed skSeed and layout
// t.
//
// For a prescribed tree this is the specification's derivation: sk_seed
// itself, with the shape and depth in the PRF address. Two bytes cannot
// tell joined trees apart, and two keys that shared a seed, differed in
// layout and still derived the same leaf at the same position would let a
// signature from each be combined into a forgery. A joined tree therefore
// takes its leaf seed from an HMAC of the whole tree encoding under sk_seed,
// so that different layouts give independent leaves.
func newLeafSecret(skSeed *node, t *Tree) leafSecret {
	ls := leafSecret{seed: *skSeed, structure: t.Structure()}
	if t.kind != kindJoin {
		return ls
	}

	mac := hmac.New(sha256.New, skSeed[:])
	mac.Write([]byte(customSeedLabel))
	mac.Write(t.Serialize())
	copy(ls.seed[:], mac.Sum(nil))

	return ls
}
