package shrincs

import (
	"bytes"
	"errors"
	"math"
	"math/big"
	"slices"
	"sort"
	"testing"

	"pgregory.net/rapid"
)

// fataler is the part of testing.T and rapid.T the checks below use.
type fataler interface {
	Fatalf(format string, args ...any)
}

// drawWeights draws between minLen and maxLen weights that do not increase.
// Half the draws are powers of two over a wide range, which give skewed
// codes, and half are small integers, which give many ties.
func drawWeights(t *rapid.T, minLen, maxLen int) []uint64 {
	count := rapid.IntRange(minLen, maxLen).Draw(t, "count")
	skewed := rapid.Bool().Draw(t, "skewed")

	weights := make([]uint64, count)
	for i := range weights {
		if skewed {
			weights[i] = 1 << rapid.IntRange(0, 40).Draw(t, "exp")
		} else {
			weights[i] = rapid.Uint64Range(0, 20).Draw(t, "w")
		}
	}
	sort.Slice(weights, func(i, j int) bool {
		return weights[i] > weights[j]
	})

	return weights
}

// codeCost returns the sum of each weight times its leaf's depth.
func codeCost(weights []uint64, depths []uint8) uint64 {
	var cost uint64
	for i, w := range weights {
		cost += w * uint64(depths[i])
	}

	return cost
}

// huffmanCost returns the cost of a Huffman code for weights, computed the
// textbook way: repeatedly merge the two lightest weights, and add each
// merged weight to the cost.
func huffmanCost(weights []uint64) uint64 {
	queue := slices.Clone(weights)
	var cost uint64
	for len(queue) > 1 {
		slices.Sort(queue)
		merged := queue[0] + queue[1]
		cost += merged
		queue = append(queue[2:], merged)
	}

	return cost
}

// bestLimitedCost returns the smallest cost of a code for weights, which do
// not increase, with no leaf deeper than limit, by trying every depth
// sequence that does not decrease. Some optimal code has such depths, since
// swapping the depths of a heavier and a lighter leaf never helps.
func bestLimitedCost(weights []uint64, limit int) uint64 {
	best := uint64(math.MaxUint64)
	depths := make([]uint8, len(weights))

	var walk func(i int, from uint8, kraft uint64)
	walk = func(i int, from uint8, kraft uint64) {
		if i == len(depths) {
			best = min(best, codeCost(weights, depths))
			return
		}
		for d := from; d <= uint8(limit); d++ {
			// Kraft terms in units of 2^-limit.
			term := uint64(1) << (limit - int(d))
			if kraft+term > 1<<limit {
				continue
			}
			depths[i] = d
			walk(i+1, d, kraft+term)
		}
	}
	walk(0, 1, 0)

	return best
}

// checkCode fails unless depths do not decrease, none exceeds limit, and
// their Kraft sum is exactly one.
func checkCode(t fataler, depths []uint8, limit int) {
	kraft := new(big.Rat)
	for i, d := range depths {
		if int(d) > limit || d == 0 {
			t.Fatalf("depth %d at %d, limit %d", d, i, limit)
		}
		if i > 0 && d < depths[i-1] {
			t.Fatalf("depths decrease at %d: %v", i, depths)
		}
		kraft.Add(kraft, new(big.Rat).SetFrac(
			big.NewInt(1), new(big.Int).Lsh(big.NewInt(1), uint(d)),
		))
	}
	if kraft.Cmp(big.NewRat(1, 1)) != 0 {
		t.Fatalf("Kraft sum %v of %v", kraft, depths)
	}
}

// checkLayout fails unless counter i of tr selects a leaf at depths[i], and
// tr has no more counters than depths.
func checkLayout(t fataler, tr Tree, depths []uint8) {
	last, ok := tr.MaxStateCounter()
	if !ok || last != uint64(len(depths)-1) {
		t.Fatalf("last counter %d, %v, want %d", last, ok,
			len(depths)-1)
	}
	for ctr, want := range depths {
		leaf, ok := tr.Leaf(uint64(ctr))
		if !ok || leaf.Depth() != want {
			t.Fatalf("counter %d: %+v, %v, want depth %d", ctr,
				leaf, ok, want)
		}
	}
}

// TestHuffmanIsAHuffmanCode checks that, where no limit binds, Huffman lays
// the leaves out at the depths of a Huffman code, and that the layout
// survives serialization.
func TestHuffmanIsAHuffmanCode(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		weights := drawWeights(t, 2, huffmanMaxDepth+1)

		depths := huffmanDepths(weights, len(weights)-1)
		checkCode(t, depths, len(weights)-1)
		if got, want := codeCost(weights, depths),
			huffmanCost(weights); got != want {

			t.Fatalf("cost %d, Huffman cost %d, weights %v", got,
				want, weights)
		}

		tr, err := Huffman(weights)
		if err != nil {
			t.Fatalf("Huffman: %v", err)
		}
		checkLayout(t, tr, depths)

		parsed, err := ParseTree(tr.Serialize())
		if err != nil {
			t.Fatalf("ParseTree: %v", err)
		}
		if !bytes.Equal(parsed.Serialize(), tr.Serialize()) {
			t.Fatalf("the layout does not survive serialization")
		}
	})
}

// TestHuffmanDepthsUnderALimit checks the length-limited code against every
// alternative on small inputs, at every limit that admits a code.
func TestHuffmanDepthsUnderALimit(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		weights := drawWeights(t, 2, 8)
		least := 0
		for 1<<least < len(weights) {
			least++
		}
		limit := rapid.IntRange(least, len(weights)-1).Draw(
			t, "limit",
		)

		depths := huffmanDepths(weights, limit)
		checkCode(t, depths, limit)
		if got, want := codeCost(weights, depths),
			bestLimitedCost(weights, limit); got != want {

			t.Fatalf("cost %d, best %d at limit %d, weights %v",
				got, want, limit, weights)
		}
	})
}

// TestHuffmanCapsTheDepth checks that weights whose Huffman code would put
// leaves below level 64 get a layout no deeper than 64, which Join accepts
// and which still addresses every counter.
func TestHuffmanCapsTheDepth(t *testing.T) {
	t.Parallel()

	// Halving weights give an unbalanced Huffman code, one leaf at each
	// depth, and these sum to exactly MaxHuffmanWeightSum.
	weights := make([]uint64, 100)
	for i := range 58 {
		weights[i] = 1 << (57 - i)
	}
	var sum uint64
	for _, w := range weights {
		sum += w
	}
	if sum != MaxHuffmanWeightSum {
		t.Fatalf("weights sum to %d", sum)
	}

	tr, err := Huffman(weights)
	if err != nil {
		t.Fatalf("Huffman: %v", err)
	}
	if tr.Depth() != huffmanMaxDepth {
		t.Fatalf("depth %d, want %d", tr.Depth(), huffmanMaxDepth)
	}

	depths := huffmanDepths(weights, huffmanMaxDepth)
	checkCode(t, depths, huffmanMaxDepth)
	checkLayout(t, tr, depths)
}

// TestHuffmanOfEqualWeightsIsBalanced checks that equal weights over a power
// of two counters give the prescribed balanced layout, and so the
// specification's key.
func TestHuffmanOfEqualWeightsIsBalanced(t *testing.T) {
	t.Parallel()

	for depth := uint8(1); depth <= 8; depth++ {
		weights := make([]uint64, 1<<depth)
		for i := range weights {
			weights[i] = 7
		}

		tr, err := Huffman(weights)
		if err != nil {
			t.Fatalf("depth %d: %v", depth, err)
		}
		want, err := Balanced(depth)
		if err != nil {
			t.Fatal(err)
		}
		if !tr.Prescribed() ||
			!bytes.Equal(tr.Serialize(), want.Serialize()) {

			t.Fatalf("depth %d: layout %x, want %x", depth,
				tr.Serialize(), want.Serialize())
		}
	}
}

// TestHuffmanRejects checks each input Huffman refuses.
func TestHuffmanRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		weights []uint64
	}{
		{"no weights", nil},
		{"one weight", []uint64{1}},
		{"increasing", []uint64{3, 2, 2, 5, 1}},
		{"sum above bound", []uint64{MaxHuffmanWeightSum, 1}},
		{"first weight above bound", []uint64{math.MaxUint64, 2}},
	}
	for _, c := range cases {
		_, err := Huffman(c.weights)
		if !errors.Is(err, ErrInvalidWeights) {
			t.Errorf("%s: %v, want ErrInvalidWeights", c.name, err)
		}
	}

	// The bound itself is accepted.
	if _, err := Huffman([]uint64{MaxHuffmanWeightSum - 1, 1}); err != nil {
		t.Fatalf("sum at the bound: %v", err)
	}
}

// TestHuffmanKeySigns signs with every counter of a key laid out by
// Huffman, cached and uncached, and checks that each signature verifies
// and has the size its leaf's depth gives.
func TestHuffmanKeySigns(t *testing.T) {
	t.Parallel()

	// A likely first signature, a few less likely ones, and a tail.
	weights := []uint64{60, 20, 8, 4, 2, 2, 1, 1, 1, 1, 0, 0}
	tr, err := Huffman(weights)
	if err != nil {
		t.Fatal(err)
	}

	seed := bytes.Repeat([]byte{0x5a}, SeedSize)
	plain, err := GenerateKey(seed, tr)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := GenerateKey(seed, tr, WithNodeCache())
	if err != nil {
		t.Fatal(err)
	}

	first, _ := tr.Leaf(0)
	if first.Depth() != 1 {
		t.Fatalf("the heaviest counter sits at depth %d", first.Depth())
	}

	msg, ctx := []byte("message"), []byte("ctx")
	for ctr := range uint64(len(weights)) {
		opt := WithStateCounter(ctr)
		sig, err := plain.Sign(msg, ctx, opt)
		if err != nil {
			t.Fatalf("counter %d: %v", ctr, err)
		}
		again, err := cached.Sign(msg, ctx, opt)
		if err != nil {
			t.Fatalf("counter %d cached: %v", ctr, err)
		}
		if !bytes.Equal(sig, again) {
			t.Fatalf("counter %d: cached signature differs", ctr)
		}

		leaf, _ := tr.Leaf(ctr)
		if len(sig) != leaf.SignatureSize() {
			t.Fatalf("counter %d: %d bytes, leaf says %d", ctr,
				len(sig), leaf.SignatureSize())
		}
		if !Verify(msg, sig, ctx, plain.PubKey()) {
			t.Fatalf("counter %d: does not verify", ctr)
		}
	}
}
