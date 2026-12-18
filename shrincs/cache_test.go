package shrincs

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// cacheTestSeed returns a fixed seed for the node cache tests.
func cacheTestSeed() []byte {
	a := sha256.Sum256([]byte("node-cache-a"))
	b := sha256.Sum256([]byte("node-cache-b"))

	return append(a[:], b[:16]...)
}

// TestNodeCacheMatchesUncached signs with every counter of a small balanced
// tree, forwards and then backwards, for every height of bottom subtree, and
// checks that the cached signer returns the bytes the uncached signer does.
// The backwards pass makes the cache reload a bottom subtree it has left.
func TestNodeCacheMatchesUncached(t *testing.T) {
	t.Parallel()

	s := Structure{Shape: ShapeBalanced, Depth: 5}
	plain, err := GenerateKey(cacheTestSeed(), mustTree(s))
	if err != nil {
		t.Fatal(err)
	}
	last, _ := mustTree(s).MaxStateCounter()
	msg, ctx := []byte("message"), []byte("ctx")

	want := make([][]byte, last+1)
	for ctr := range want {
		want[ctr], err = plain.Sign(
			msg, ctx, WithStateCounter(uint64(ctr)),
		)
		if err != nil {
			t.Fatal(err)
		}
	}

	for bottom := uint8(0); bottom <= s.Depth+1; bottom++ {
		cached, err := ParsePrivateKey(plain.Serialize())
		if err != nil {
			t.Fatal(err)
		}
		c, err := newNodeCache(
			&cached.pub.pkSeed, &cached.leaf, &cached.tree, bottom,
		)
		if err != nil {
			t.Fatal(err)
		}
		if c.root != plain.pub.sfRoot {
			t.Fatalf("bottom %d: root differs", bottom)
		}
		cached.cache = c

		order := make([]uint64, 0, 2*len(want))
		for ctr := uint64(0); ctr <= last; ctr++ {
			order = append(order, ctr)
		}
		for ctr := int(last); ctr >= 0; ctr-- {
			order = append(order, uint64(ctr))
		}
		for _, ctr := range order {
			sig, err := cached.Sign(msg, ctx, WithStateCounter(ctr))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(sig, want[ctr]) {
				t.Fatalf("bottom %d ctr %d: cached signature "+
					"differs", bottom, ctr)
			}
			if !Verify(msg, sig, ctx, plain.PubKey()) {
				t.Fatalf("bottom %d ctr %d: does not verify",
					bottom, ctr)
			}
		}
	}
}

// TestWithNodeCacheSameKey checks that the option changes neither the key
// nor any signature, including the stateless fallback past the last leaf,
// and that it is accepted and ignored for a tree with no stateful leaves.
func TestWithNodeCacheSameKey(t *testing.T) {
	t.Parallel()

	structures := []Structure{
		{Shape: ShapeBalanced, Depth: 0},
		{Shape: ShapeBalanced, Depth: 1},
		{Shape: ShapeBalanced, Depth: 7},
		{Shape: ShapeUnbalanced, Depth: 9},
	}
	for _, s := range structures {
		plain, err := GenerateKey(cacheTestSeed(), mustTree(s))
		if err != nil {
			t.Fatal(err)
		}
		cached, err := GenerateKey(cacheTestSeed(), mustTree(s), WithNodeCache())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(plain.Serialize(), cached.Serialize()) {
			t.Fatalf("%+v: keys differ", s)
		}
		if (cached.cache != nil) != mustTree(s).cacheable() {
			t.Fatalf("%+v: cache presence is wrong", s)
		}

		last, _ := mustTree(s).MaxStateCounter()
		for _, ctr := range []uint64{0, 1, last / 2, last, last + 1} {
			a, err := plain.Sign(nil, nil, WithStateCounter(ctr))
			if err != nil {
				t.Fatal(err)
			}
			b, err := cached.Sign(nil, nil, WithStateCounter(ctr))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(a, b) {
				t.Fatalf("%+v ctr %d: signatures differ", s, ctr)
			}
		}
	}
}

// TestBuildNodeCache checks that a parsed key gains a working cache, that a
// second call is a no-op, and that a key whose stored root is wrong is
// rejected.
func TestBuildNodeCache(t *testing.T) {
	t.Parallel()

	s := Structure{Shape: ShapeBalanced, Depth: 6}
	plain, err := GenerateKey(cacheTestSeed(), mustTree(s))
	if err != nil {
		t.Fatal(err)
	}

	parsed, err := ParsePrivateKey(plain.Serialize())
	if err != nil {
		t.Fatal(err)
	}
	if err := parsed.BuildNodeCache(); err != nil {
		t.Fatal(err)
	}
	first := parsed.cache
	if first == nil {
		t.Fatal("no cache attached")
	}
	if err := parsed.BuildNodeCache(); err != nil || parsed.cache != first {
		t.Fatal("second call replaced the cache")
	}
	a, _ := plain.Sign([]byte("m"), nil, WithStateCounter(40))
	b, _ := parsed.Sign([]byte("m"), nil, WithStateCounter(40))
	if !bytes.Equal(a, b) {
		t.Fatal("signatures differ")
	}

	raw := plain.Serialize()
	raw[len(raw)-1] ^= 1
	bad, err := ParsePrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.BuildNodeCache(); !errors.Is(err, ErrNodeCacheMismatch) {
		t.Fatalf("got %v, want ErrNodeCacheMismatch", err)
	}
	if bad.cache != nil {
		t.Fatal("a mismatched cache was attached")
	}

	u, err := GenerateKey(cacheTestSeed(), mustTree(Structure{
		Shape: ShapeUnbalanced, Depth: 4,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := u.BuildNodeCache(); err != nil || u.cache == nil {
		t.Fatal("an unbalanced key must gain a cache")
	}

	leafOnly, err := GenerateKey(cacheTestSeed(), Unbalanced(0))
	if err != nil {
		t.Fatal(err)
	}
	if err := leafOnly.BuildNodeCache(); err != nil ||
		leafOnly.cache != nil {

		t.Fatal("a key with no stateful leaves must be left " +
			"without a cache")
	}
}

// TestNodeCacheTooDeep checks that a tree too deep to cache is refused
// before any work is done, both just past the limit and at the deepest tree
// the package allows.
func TestNodeCacheTooDeep(t *testing.T) {
	t.Parallel()

	depths := []uint8{
		BXMSSMaxDepth, cacheBottomLevels + cacheMaxTopLevels + 1,
	}
	for _, depth := range depths {
		s := Structure{Shape: ShapeBalanced, Depth: depth}
		_, err := GenerateKey(cacheTestSeed(), mustTree(s), WithNodeCache())
		if !errors.Is(err, ErrNodeCacheUnsupported) {
			t.Fatalf("depth %d: got %v, want "+
				"ErrNodeCacheUnsupported", depth, err)
		}
	}
}

// TestNodeCacheConcurrentSign signs from several goroutines whose counters
// fall in different bottom subtrees, so they contend for the cached one.
func TestNodeCacheConcurrentSign(t *testing.T) {
	t.Parallel()

	s := Structure{Shape: ShapeBalanced, Depth: 4}
	plain, err := GenerateKey(cacheTestSeed(), mustTree(s))
	if err != nil {
		t.Fatal(err)
	}
	cached, err := ParsePrivateKey(plain.Serialize())
	if err != nil {
		t.Fatal(err)
	}
	c, err := newNodeCache(
		&cached.pub.pkSeed, &cached.leaf, &cached.tree, 2,
	)
	if err != nil {
		t.Fatal(err)
	}
	cached.cache = c

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 16 {
				ctr := uint64((i*5 + g*3) % 16)
				want, _ := plain.Sign(
					nil, nil, WithStateCounter(ctr),
				)
				got, err := cached.Sign(
					nil, nil, WithStateCounter(ctr),
				)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("ctr %d: wrong signature", ctr)
				}
			}
		})
	}
	wg.Wait()
}

// benchCachedKey returns a balanced key of the given depth with a node
// cache.
func benchCachedKey(b *testing.B, depth uint8) *PrivateKey {
	sk, err := GenerateKey(cacheTestSeed(), mustTree(Structure{
		Shape: ShapeBalanced, Depth: depth,
	}), WithNodeCache())
	if err != nil {
		b.Fatal(err)
	}

	return sk
}

// benchSignCounters signs with consecutive counters, which is how a channel
// uses a key, so the cost of moving between bottom subtrees is included.
func benchSignCounters(b *testing.B, sk *PrivateKey) {
	last, _ := sk.tree.MaxStateCounter()
	msg := []byte("msg")

	var ctr uint64
	for b.Loop() {
		_, err := sk.Sign(msg, nil, WithStateCounter(ctr%(last+1)))
		if err != nil {
			b.Fatal(err)
		}
		ctr++
	}
}

func BenchmarkSignStatefulBXMSS12(b *testing.B) {
	sk, err := GenerateKey(cacheTestSeed(), mustTree(Structure{
		Shape: ShapeBalanced, Depth: 12,
	}))
	if err != nil {
		b.Fatal(err)
	}
	benchSignCounters(b, sk)
}

func BenchmarkSignStatefulCachedBXMSS12(b *testing.B) {
	benchSignCounters(b, benchCachedKey(b, 12))
}

func BenchmarkSignStatefulCachedBXMSS16(b *testing.B) {
	benchSignCounters(b, benchCachedKey(b, 16))
}

func BenchmarkGenerateKeyBXMSS12(b *testing.B) {
	s := Structure{Shape: ShapeBalanced, Depth: 12}
	for b.Loop() {
		if _, err := GenerateKey(cacheTestSeed(), mustTree(s)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGenerateKeyCachedBXMSS12(b *testing.B) {
	for b.Loop() {
		benchCachedKey(b, 12)
	}
}

// BenchmarkGenerateKeyCached generates balanced keys with a node cache at
// depths on either side of the bottom subtree height, where the way key
// generation spreads its work over the CPUs changes.
func BenchmarkGenerateKeyCached(b *testing.B) {
	for _, depth := range []uint8{1, 7, 8, 11, 12, 16} {
		b.Run(fmt.Sprintf("d=%d", depth), func(b *testing.B) {
			for b.Loop() {
				benchCachedKey(b, depth)
			}
		})
	}
}

// BenchmarkGenerateKeyCachedJoin generates a key with a node cache for the
// layout of a channel: a balanced part for routine signatures beside a
// short unbalanced chain.
func BenchmarkGenerateKeyCachedJoin(b *testing.B) {
	bal, err := Balanced(12)
	if err != nil {
		b.Fatal(err)
	}
	tr, err := Join(bal, Unbalanced(8))
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		_, err := GenerateKey(cacheTestSeed(), tr, WithNodeCache())
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSignStatefulCachedCrossing signs alternately with the last
// counter of one bottom subtree and the first of the next, so that every
// signature rebuilds the cached bottom subtree.
func BenchmarkSignStatefulCachedCrossing(b *testing.B) {
	sk := benchCachedKey(b, 12)
	msg := []byte("msg")

	ctr := uint64(1<<cacheBottomLevels - 1)
	for b.Loop() {
		_, err := sk.Sign(msg, nil, WithStateCounter(ctr))
		if err != nil {
			b.Fatal(err)
		}
		ctr ^= 1<<(cacheBottomLevels+1) - 1
	}
}

// BenchmarkSignStatefulCachedSequential signs with consecutive counters
// across several bottom subtrees of a depth-12 key and reports the mean, and
// the worst signature at a subtree boundary, which is where a signer without
// prefetch rebuilds a subtree inline.
func BenchmarkSignStatefulCachedSequential(b *testing.B) {
	sk := benchCachedKey(b, 12)
	msg := []byte("msg")
	last, _ := sk.tree.MaxStateCounter()

	var (
		ctr      uint64
		boundary time.Duration
	)
	for b.Loop() {
		start := time.Now()
		_, err := sk.Sign(msg, nil, WithStateCounter(ctr))
		if err != nil {
			b.Fatal(err)
		}
		if ctr > 0 && ctr%(1<<cacheBottomLevels) == 0 {
			boundary = max(boundary, time.Since(start))
		}
		ctr = (ctr + 1) % (last + 1)
	}
	b.ReportMetric(float64(boundary.Microseconds()), "max-boundary-µs")
}
