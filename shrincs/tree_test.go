package shrincs

import (
	"bytes"
	"errors"
	"testing"

	"pgregory.net/rapid"
)

// drawTree draws a layout with at most the given depth, small enough that a
// key can be generated for it in a test.
func drawTree(t *rapid.T, maxDepth int, label string) Tree {
	kind := rapid.IntRange(0, 3).Draw(t, label+"/kind")
	if maxDepth == 0 {
		return Tree{}
	}

	switch kind {
	case 0:
		depth := rapid.IntRange(0, maxDepth).Draw(t, label+"/depth")
		return Unbalanced(uint8(depth))

	case 1:
		depth := rapid.IntRange(0, min(maxDepth, 3)).Draw(
			t, label+"/depth",
		)
		tr, err := Balanced(uint8(depth))
		if err != nil {
			t.Fatalf("Balanced(%d): %v", depth, err)
		}

		return tr

	case 2:
		// A Huffman layout of n leaves is at most n-1 deep.
		weights := drawWeights(t, 2, maxDepth+1)
		tr, err := Huffman(weights)
		if err != nil {
			t.Fatalf("Huffman(%v): %v", weights, err)
		}

		return tr

	default:
		left := drawTree(t, maxDepth-1, label+"/l")
		right := drawTree(t, maxDepth-1, label+"/r")
		tr, err := Join(left, right)
		if err != nil {
			t.Fatalf("Join: %v", err)
		}

		return tr
	}
}

// leavesOf returns every leaf of tr in counter order.
func leavesOf(t *rapid.T, tr Tree) []Leaf {
	last, ok := tr.MaxStateCounter()
	if !ok {
		return nil
	}

	leaves := make([]Leaf, 0, last+1)
	for ctr := uint64(0); ctr <= last; ctr++ {
		leaf, sel := tr.Leaf(ctr)
		if !sel {
			t.Fatalf("counter %d selects no leaf", ctr)
		}
		leaves = append(leaves, leaf)
	}

	return leaves
}

// TestTreeLeavesFormATree checks, for layouts of every kind, that the
// counters select distinct leaves, that no leaf sits above another, that
// the leaves fill the tree with no gap, that an index fits its depth as the
// verifier requires, and that the deepest leaf is at the depth the layout
// reports.
func TestTreeLeavesFormATree(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		tr := drawTree(t, 6, "tree")
		leaves := leavesOf(t, tr)
		if tr.Depth() == 0 {
			if len(leaves) != 0 {
				t.Fatalf("depth 0 has stateful leaves")
			}
			return
		}

		// Each leaf at depth d covers 2^(max-d) of the positions at
		// the deepest level. The leaves form a full binary tree
		// exactly when those ranges are disjoint and cover every
		// position.
		maxDepth := tr.Depth()
		covered := make([]bool, 1<<maxDepth)

		var deepest uint8
		for ctr, leaf := range leaves {
			if leaf.depth == 0 || leaf.depth > maxDepth {
				t.Fatalf("counter %d: depth %d outside 1..%d",
					ctr, leaf.depth, maxDepth)
			}
			if leaf.index>>leaf.depth != 0 {
				t.Fatalf("counter %d: index %d does not fit "+
					"depth %d", ctr, leaf.index, leaf.depth)
			}
			deepest = max(deepest, leaf.depth)

			width := uint64(1) << (maxDepth - leaf.depth)
			for i := range width {
				pos := leaf.index*width + i
				if covered[pos] {
					t.Fatalf("counter %d: leaf %+v "+
						"overlaps another", ctr, leaf)
				}
				covered[pos] = true
			}
		}
		for pos, ok := range covered {
			if !ok {
				t.Fatalf("position %d is under no leaf", pos)
			}
		}
		if deepest != maxDepth {
			t.Fatalf("deepest leaf %d, layout reports %d", deepest,
				maxDepth)
		}

		last, _ := tr.MaxStateCounter()
		beyond := rapid.Uint64Min(last+1).Draw(t, "beyond")
		if _, sel := tr.Leaf(beyond); sel {
			t.Fatalf("counter %d past %d selected a leaf", beyond,
				last)
		}
	})
}

// TestEveryLeafOfATreeSigns generates a key for layouts of every kind, with
// and without the node cache, and checks for every counter that both keys
// give the same signature, that it verifies, and that it has the size its
// leaf reports. A counter past the last leaf must fall back to the
// stateless path.
func TestEveryLeafOfATreeSigns(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		tr := drawTree(t, 4, "tree")
		seed := rapid.SliceOfN(rapid.Byte(), SeedSize, SeedSize).Draw(
			t, "seed",
		)

		plain, err := GenerateKey(seed, tr)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		cached, err := GenerateKey(seed, tr)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}

		// A small bottom subtree splits each balanced part into a
		// top and several bottom subtrees, as a large tree is split
		// under the default.
		if tr.cacheable() {
			bottom := rapid.IntRange(0, 3).Draw(t, "bottom")
			cached.cache, err = newNodeCache(
				&cached.pub.pkSeed, &cached.leaf, &cached.tree,
				uint8(bottom),
			)
			if err != nil {
				t.Fatalf("newNodeCache: %v", err)
			}
			if cached.cache.root != plain.pub.sfRoot {
				t.Fatalf("the cache computed another root")
			}
		}

		msg, ctx := []byte("message"), []byte("ctx")
		leaves := leavesOf(t, tr)

		// Signing backwards after forwards makes each balanced part
		// reload a bottom subtree it has left.
		order := make([]int, 0, 2*len(leaves))
		for ctr := range leaves {
			order = append(order, ctr)
		}
		for ctr := len(leaves) - 1; ctr >= 0; ctr-- {
			order = append(order, ctr)
		}
		for _, ctr := range order {
			leaf := leaves[ctr]
			opt := WithStateCounter(uint64(ctr))

			want, err := plain.Sign(msg, ctx, opt)
			if err != nil {
				t.Fatalf("counter %d: %v", ctr, err)
			}
			got, err := cached.Sign(msg, ctx, opt)
			if err != nil {
				t.Fatalf("counter %d cached: %v", ctr, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("counter %d: cached signature differs",
					ctr)
			}
			if len(want) != leaf.SignatureSize() {
				t.Fatalf("counter %d: %d bytes, leaf says %d",
					ctr, len(want), leaf.SignatureSize())
			}
			if want[0] != FXMSSHeight-leaf.Depth() {
				t.Fatalf("counter %d: signed at height %d, "+
					"leaf depth %d", ctr, want[0],
					leaf.Depth())
			}
			if !Verify(msg, want, ctx, plain.PubKey()) {
				t.Fatalf("counter %d: does not verify", ctr)
			}
		}

		sig, err := cached.Sign(
			msg, ctx, WithStateCounter(uint64(len(leaves))),
		)
		if err != nil {
			t.Fatal(err)
		}
		if len(sig) != StatelessSignatureSize {
			t.Fatalf("past the last leaf: %d bytes", len(sig))
		}
	})
}

// TestJoinedTreeForAChannel builds the layout the type exists for, a
// balanced tree for routine signatures beside a short unbalanced chain, and
// checks the counter order and the sizes it gives.
func TestJoinedTreeForAChannel(t *testing.T) {
	t.Parallel()

	routine, err := Balanced(4)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := Join(routine, Unbalanced(3))
	if err != nil {
		t.Fatal(err)
	}
	if tr.Prescribed() || tr.Depth() != 5 {
		t.Fatalf("prescribed %v, depth %d", tr.Prescribed(), tr.Depth())
	}
	if last, ok := tr.MaxStateCounter(); !ok || last != 16+4-1 {
		t.Fatalf("last counter %d, %v", last, ok)
	}

	// The balanced part comes first, one level deeper than it would be
	// alone.
	for ctr := range uint64(16) {
		leaf, ok := tr.Leaf(ctr)
		if !ok || leaf.Depth() != 5 || leaf.Index() != ctr {
			t.Fatalf("counter %d: %+v, %v", ctr, leaf, ok)
		}
	}

	// Then the chain under the root's right child, shallowest first.
	wantDepth := []uint8{2, 3, 4, 4}
	wantIndex := []uint64{0b11, 0b101, 0b1001, 0b1000}
	for i := range wantDepth {
		leaf, ok := tr.Leaf(16 + uint64(i))
		if !ok || leaf.Depth() != wantDepth[i] ||
			leaf.Index() != wantIndex[i] {

			t.Fatalf("chain leaf %d: %+v, %v", i, leaf, ok)
		}
	}

	first, _ := tr.Leaf(16)
	routineLeaf, _ := tr.Leaf(0)
	if first.SignatureSize() != StatefulSignatureSizeMin+n ||
		routineLeaf.SignatureSize()-first.SignatureSize() != 3*n {

		t.Fatalf("sizes: chain %d, routine %d", first.SignatureSize(),
			routineLeaf.SignatureSize())
	}
}

// TestJoinRejects checks each bound Join enforces, with the largest layout
// that is accepted beside the smallest that is not.
func TestJoinRejects(t *testing.T) {
	t.Parallel()

	balanced := func(depth uint8) Tree {
		tr, err := Balanced(depth)
		if err != nil {
			t.Fatalf("Balanced(%d): %v", depth, err)
		}

		return tr
	}

	tests := []struct {
		name        string
		left, right Tree
		ok          bool
	}{
		{"deepest left", Unbalanced(FXMSSHeight - 1), Tree{}, true},
		{"left too deep", Unbalanced(FXMSSHeight), Tree{}, false},
		{"widest right", Tree{}, Unbalanced(fxmssIndexBits - 1), true},
		{"right too wide", Tree{}, Unbalanced(fxmssIndexBits), false},
		{"widest balanced right", Tree{}, balanced(31), true},
		{"balanced right too wide", Tree{}, balanced(32), false},
		{"largest balanced tree", balanced(31), balanced(31), true},
		// No valid 32-bit layout exhausts a uint64 counter. Supply
		// the overflowing count directly to exercise the carry check.
		{"too many leaves", Tree{last: ^uint64(0)}, Tree{}, false},
	}
	for _, test := range tests {
		tr, err := Join(test.left, test.right)
		if test.ok && err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if !test.ok && !errors.Is(err, ErrInvalidStructure) {
			t.Fatalf("%s: got %v, want ErrInvalidStructure",
				test.name, err)
		}
		if !test.ok {
			continue
		}

		// Whatever Join accepts must be addressable: the last leaf
		// has an index that fits 32 bits at its depth.
		last, _ := tr.MaxStateCounter()
		leaf, ok := tr.Leaf(last)
		if !ok {
			t.Fatalf("%s: last counter selects no leaf", test.name)
		}
		if leaf.index>>min(leaf.depth, fxmssIndexBits) != 0 {
			t.Fatalf("%s: last leaf %+v does not fit", test.name,
				leaf)
		}
	}

	if _, err := Balanced(BXMSSMaxDepth + 1); !errors.Is(
		err, ErrInvalidStructure) {

		t.Fatalf("Balanced(33): %v", err)
	}
}

// TestDeepLeftSpineSigns checks a joined layout whose leaves reach below the
// width of an index, where only the left spine can be addressed: every leaf
// must still give a signature that verifies.
func TestDeepLeftSpineSigns(t *testing.T) {
	t.Parallel()

	tr, err := Join(Unbalanced(100), Unbalanced(2))
	if err != nil {
		t.Fatal(err)
	}
	seed := bytes.Repeat([]byte{7}, SeedSize)
	sk, err := GenerateKey(seed, tr, WithNodeCache())
	if err != nil {
		t.Fatal(err)
	}

	last, _ := tr.MaxStateCounter()
	for _, ctr := range []uint64{0, 62, 63, 64, 99, 100, 101, last} {
		leaf, _ := tr.Leaf(ctr)
		sig, err := sk.Sign(nil, nil, WithStateCounter(ctr))
		if err != nil {
			t.Fatal(err)
		}
		if len(sig) != leaf.SignatureSize() ||
			!Verify(nil, sig, nil, sk.PubKey()) {

			t.Fatalf("counter %d at depth %d: bad signature", ctr,
				leaf.Depth())
		}
	}
}

// TestWideIndexUnderARightTurnSigns checks a layout whose leaves under the
// root's right child have indexes that use all 32 bits.
func TestWideIndexUnderARightTurnSigns(t *testing.T) {
	t.Parallel()

	tr, err := Join(Tree{}, Unbalanced(fxmssIndexBits-1))
	if err != nil {
		t.Fatal(err)
	}
	sk, err := GenerateKey(
		bytes.Repeat([]byte{8}, SeedSize), tr, WithNodeCache(),
	)
	if err != nil {
		t.Fatal(err)
	}

	last, _ := tr.MaxStateCounter()
	for ctr := uint64(0); ctr <= last; ctr++ {
		leaf, _ := tr.Leaf(ctr)
		sig, err := sk.Sign(nil, nil, WithStateCounter(ctr))
		if err != nil {
			t.Fatal(err)
		}
		if len(sig) != leaf.SignatureSize() ||
			!Verify(nil, sig, nil, sk.PubKey()) {

			t.Fatalf("counter %d at depth %d: bad signature", ctr,
				leaf.Depth())
		}
	}
}

// TestJoinBoundsTheEncoding checks that Join refuses a layout whose
// encoding ParseTree would refuse, so that every key GenerateKey returns can
// be parsed back from its serialized form.
func TestJoinBoundsTheEncoding(t *testing.T) {
	t.Parallel()

	// A complete tree of joins over 2^k leaves encodes in 3*2^k - 1
	// bytes: 1,535 at k = 9, 3,071 at k = 10 and 6,143 at k = 11.
	tr := Tree{}
	var err error
	for k := 1; k <= 10; k++ {
		tr, err = Join(tr, tr)
		if err != nil {
			t.Fatalf("2^%d leaves: %v", k, err)
		}
	}
	if len(tr.Serialize()) != 3071 {
		t.Fatalf("encoding is %d bytes", len(tr.Serialize()))
	}
	if _, err := ParseTree(tr.Serialize()); err != nil {
		t.Fatalf("ParseTree: %v", err)
	}
	if _, err := Join(tr, tr); !errors.Is(err, ErrInvalidStructure) {
		t.Fatalf("2^11 leaves: got %v, want ErrInvalidStructure", err)
	}

	// Whatever Join accepts on the way to the bound, ParseTree accepts.
	for {
		next, err := Join(tr, Tree{})
		if err != nil {
			break
		}
		tr = next
	}
	if _, err := ParseTree(tr.Serialize()); err != nil {
		t.Fatalf("ParseTree of %d bytes: %v", len(tr.Serialize()), err)
	}
}

// TestTreeSerialization checks that a layout survives its encoding, that a
// prescribed layout encodes as the specification's two bytes, and that
// ParseTree refuses every malformed encoding.
func TestTreeSerialization(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		tr := drawTree(t, 8, "tree")
		enc := tr.Serialize()

		back, err := ParseTree(enc)
		if err != nil {
			t.Fatalf("ParseTree: %v", err)
		}
		if !bytes.Equal(back.Serialize(), enc) {
			t.Fatalf("round trip differs")
		}
		if back.Depth() != tr.Depth() || back.last != tr.last ||
			int(max(tr.size, 2)) != len(enc) {

			t.Fatalf("parsed layout differs")
		}

		if tr.Prescribed() {
			s := tr.Structure()
			if !bytes.Equal(enc, []byte{byte(s.Shape), s.Depth}) {
				t.Fatalf("prescribed encoding %x", enc)
			}
		}

		// No strict prefix is an encoding, and neither is the
		// encoding with a byte after it.
		cut := rapid.IntRange(0, len(enc)-1).Draw(t, "cut")
		if _, err := ParseTree(enc[:cut]); !errors.Is(
			err, ErrInvalidStructure) {

			t.Fatalf("prefix of %d bytes: %v", cut, err)
		}
		if _, err := ParseTree(append(enc, 0)); !errors.Is(
			err, ErrInvalidStructure) {

			t.Fatalf("trailing byte: %v", err)
		}
	})

	bad := [][]byte{
		nil,
		{3, 1},
		{byte(kindBalanced), BXMSSMaxDepth + 1},
		{byte(kindJoin), 0, FXMSSHeight, 0, 0},
		make([]byte, MaxTreeEncodingSize+1),
	}
	for _, enc := range bad {
		if _, err := ParseTree(enc); !errors.Is(err, ErrInvalidStructure) {
			t.Fatalf("ParseTree(%x...): %v", enc[:min(len(enc), 5)],
				err)
		}
	}
}

// TestCustomKeySerialization checks that a key with a joined layout
// round-trips through its serialized form and still signs the same bytes,
// and that ParsePrivateKey refuses a key whose structure bytes and tree
// disagree.
func TestCustomKeySerialization(t *testing.T) {
	t.Parallel()

	routine, _ := Balanced(3)
	tr, err := Join(routine, Unbalanced(2))
	if err != nil {
		t.Fatal(err)
	}
	seed := bytes.Repeat([]byte{9}, SeedSize)
	sk, err := GenerateKey(seed, tr)
	if err != nil {
		t.Fatal(err)
	}

	enc := sk.Serialize()
	if len(enc) != PrivateKeySize+len(tr.Serialize()) ||
		Shape(enc[64]) != ShapeCustom || enc[65] != tr.Depth() {

		t.Fatalf("custom key encoding: %d bytes, structure %x",
			len(enc), enc[64:66])
	}

	parsed, err := ParsePrivateKey(enc)
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	if !bytes.Equal(parsed.Serialize(), enc) {
		t.Fatalf("round trip differs")
	}
	last, _ := tr.MaxStateCounter()
	for ctr := uint64(0); ctr <= last; ctr++ {
		a, _ := sk.Sign(nil, nil, WithStateCounter(ctr))
		b, _ := parsed.Sign(nil, nil, WithStateCounter(ctr))
		if !bytes.Equal(a, b) {
			t.Fatalf("counter %d: parsed key signs differently", ctr)
		}
	}

	// The depth byte must be the depth of the tree that follows.
	wrongDepth := bytes.Clone(enc)
	wrongDepth[65]++
	if _, err := ParsePrivateKey(wrongDepth); !errors.Is(
		err, ErrInvalidStructure) {

		t.Fatalf("wrong depth byte: %v", err)
	}

	// The custom flag must be followed by a joined tree, not by a
	// prescribed one, which has its own flag.
	prescribed := append(bytes.Clone(enc[:PrivateKeySize]), 1, 3)
	prescribed[65] = 3
	if _, err := ParsePrivateKey(prescribed); !errors.Is(
		err, ErrInvalidStructure) {

		t.Fatalf("custom flag on a prescribed tree: %v", err)
	}

	// A prescribed key is exactly the specification's 82 bytes.
	plain, err := GenerateKey(seed, routine)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePrivateKey(append(plain.Serialize(), 0)); !errors.Is(
		err, ErrInvalidKeySize) {

		t.Fatalf("prescribed key with a trailing byte: %v", err)
	}
}

// TestLayoutsFromOneSeedShareNoLeaf checks that two different layouts
// generated from one seed have no WOTS+C leaf in common, including a joined
// layout that places its leaves exactly where a prescribed one does. A
// shared leaf would be a one-time key signing under two public keys.
func TestLayoutsFromOneSeedShareNoLeaf(t *testing.T) {
	t.Parallel()

	b1, _ := Balanced(1)
	b2, _ := Balanced(2)
	sameAsB2, err := Join(b1, b1)
	if err != nil {
		t.Fatal(err)
	}
	other, err := Join(b1, Unbalanced(1))
	if err != nil {
		t.Fatal(err)
	}

	seed := bytes.Repeat([]byte{3}, SeedSize)
	layouts := []Tree{b2, sameAsB2, other, Unbalanced(2)}

	seen := make(map[node]int)
	for i, tr := range layouts {
		sk, err := GenerateKey(seed, tr)
		if err != nil {
			t.Fatal(err)
		}

		h := newHasher(&sk.pub.pkSeed)
		last, _ := tr.MaxStateCounter()
		for ctr := uint64(0); ctr <= last; ctr++ {
			leaf, _ := tr.Leaf(ctr)
			pub := h.wotsCPubKey(
				&sk.leaf, FXMSSHeight-leaf.depth, leaf.index,
			)
			if j, dup := seen[pub]; dup {
				t.Fatalf("layouts %d and %d share a leaf", j, i)
			}
			seen[pub] = i
		}
	}
}
