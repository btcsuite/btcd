package shrincs

import (
	"errors"
	"runtime"
	"sync"
)

// The stateful signer in this package recomputes the whole FXMSS tree for
// every signature, so a balanced tree of depth d costs 2^d leaf key
// generations per signature. A node cache removes that cost. It keeps the
// top of the tree, and the one bottom subtree that holds the leaf in use, so
// that a signature reads its authentication path from memory. Only when the
// state counter moves into the next bottom subtree is that subtree rebuilt.
//
// The cache holds public tree nodes only, never secret key material, and it
// never changes a signature: a cached key and an uncached key produce the
// same bytes for the same inputs.

const (
	// cacheBottomLevels is the height of the bottom subtree a node cache
	// keeps in full. A signature that moves to the next bottom subtree
	// pays for 2^cacheBottomLevels leaves; every other signature pays
	// for none.
	cacheBottomLevels = 10

	// cacheMaxTopLevels bounds the top part of a node cache, which holds
	// 2^(levels+1) nodes of 16 bytes. A tree deeper than
	// cacheBottomLevels+cacheMaxTopLevels cannot be cached, and at that
	// depth could not be generated in the first place.
	cacheMaxTopLevels = 20
)

// ErrNodeCacheUnsupported is returned when a node cache is requested for a
// balanced tree that is too deep to hold one.
var ErrNodeCacheUnsupported = errors.New("shrincs: tree too deep for a " +
	"node cache")

// ErrNodeCacheMismatch is returned when the root a node cache computes is
// not the stateful root stored in the key, which means the serialized key
// was not self-consistent.
var ErrNodeCacheMismatch = errors.New("shrincs: node cache root does not " +
	"match the key")

// KeyOption configures GenerateKey.
type KeyOption func(*keyOptions)

// keyOptions collects the optional inputs to GenerateKey.
type keyOptions struct {
	nodeCache bool
}

// WithNodeCache makes GenerateKey keep the nodes of a balanced FXMSS tree
// that stateful signing needs, so that a stateful signature no longer
// recomputes the tree. Key generation already computes these nodes, and with
// this option it does so on all CPUs. The option has no effect on an
// unbalanced tree, whose signatures are already cheap. It fails with
// ErrNodeCacheUnsupported for a balanced tree too deep to cache.
func WithNodeCache() KeyOption {
	return func(o *keyOptions) {
		o.nodeCache = true
	}
}

// nodeCache holds the FXMSS nodes of a balanced tree that a stateful
// signature reads its authentication path from.
type nodeCache struct {
	mu sync.Mutex

	// split is the depth of the roots of the bottom subtrees.
	split uint8

	// bottom is the height of a bottom subtree.
	bottom uint8

	// top[d][i] is the node at depth d and index i, for d up to split.
	top [][]node

	// sub[k][i] is the node at depth split+k of the bottom subtree
	// subIndex, with i counted from that subtree's left edge. A new
	// cache holds bottom subtree zero, where the state counter starts.
	sub      [][]node
	subIndex uint64
}

// cacheable reports whether a node cache does anything for s.
func (s Structure) cacheable() bool {
	return s.balanced() && s.Depth > 0
}

// fxmssSubtree computes every node of the subtree whose root is at
// (rootIndex, rootDepth) and whose leaves are the tree's leaves, in a
// balanced tree. Row k of the result holds the 2^k nodes at depth
// rootDepth+k, left to right.
func (t *hasher) fxmssSubtree(skSeed *node, rootIndex uint64,
	rootDepth uint8, s Structure) [][]node {

	levels := s.Depth - rootDepth
	rows := make([][]node, levels+1)

	leafHeight := FXMSSHeight - s.Depth
	first := rootIndex << levels
	rows[levels] = make([]node, 1<<levels)
	for i := range rows[levels] {
		rows[levels][i] = t.wotsCPubKey(
			skSeed, leafHeight, first+uint64(i), s,
		)
	}

	for k := int(levels) - 1; k >= 0; k-- {
		rows[k] = t.fxmssFold(
			rows[k+1], rootIndex<<k, rootDepth+uint8(k),
		)
	}

	return rows
}

// fxmssFold hashes a row of sibling pairs into the row of their parents,
// which sits at the given depth and starts at index first.
func (t *hasher) fxmssFold(children []node, first uint64, depth uint8) []node {
	parents := make([]node, len(children)/2)
	for i := range parents {
		adrs := fxmssTreeAddr(FXMSSHeight-depth, first+uint64(i))
		parents[i] = t.h2(&adrs, &children[2*i], &children[2*i+1])
	}

	return parents
}

// newNodeCache builds the top of the tree of a balanced structure, keeping
// bottom subtrees of the given height out of it. It computes every leaf of
// the tree once, on all CPUs, and returns the cache and the tree's root.
func newNodeCache(pkSeed, skSeed *node, s Structure,
	bottom uint8) (*nodeCache, error) {

	bottom = min(bottom, s.Depth)
	split := s.Depth - bottom
	if split > cacheMaxTopLevels {
		return nil, ErrNodeCacheUnsupported
	}

	// The roots of the bottom subtrees are independent of each other, so
	// each worker takes the next one that has not been started.
	roots := make([]node, 1<<split)
	var first [][]node
	next := make(chan uint64)
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), len(roots)) {
		wg.Go(func() {
			t := newHasher(pkSeed)
			for j := range next {
				rows := t.fxmssSubtree(skSeed, j, split, s)
				roots[j] = rows[0][0]
				if j == 0 {
					first = rows
				}
			}
		})
	}
	for j := range roots {
		next <- uint64(j)
	}
	close(next)
	wg.Wait()

	c := &nodeCache{
		split:  split,
		bottom: bottom,
		top:    make([][]node, split+1),
		sub:    first,
	}
	c.top[split] = roots

	t := newHasher(pkSeed)
	for d := int(split) - 1; d >= 0; d-- {
		c.top[d] = t.fxmssFold(c.top[d+1], 0, uint8(d))
	}

	return c, nil
}

// root returns the root of the cached tree.
func (c *nodeCache) root() node {
	return c.top[0][0]
}

// authPath appends the authentication path of the leaf at index to sig,
// rebuilding the cached bottom subtree first if the leaf is outside it.
func (c *nodeCache) authPath(sig []byte, t *hasher, skSeed *node,
	index uint64, s Structure) []byte {

	c.mu.Lock()
	defer c.mu.Unlock()

	subIndex := index >> c.bottom
	if c.subIndex != subIndex {
		c.sub = t.fxmssSubtree(skSeed, subIndex, c.split, s)
		c.subIndex = subIndex
	}

	for level := range s.Depth {
		depth := s.Depth - level
		sibling := (index >> level) ^ 1

		var x *node
		if depth > c.split {
			k := depth - c.split
			x = &c.sub[k][sibling-subIndex<<k]
		} else {
			x = &c.top[depth][sibling]
		}
		sig = append(sig, x[:]...)
	}

	return sig
}

// BuildNodeCache computes and attaches the node cache that WithNodeCache
// describes to a key that does not have one, such as a key returned by
// ParsePrivateKey. It costs as much as generating the key. It checks the
// computed root against the key and fails with ErrNodeCacheMismatch if they
// differ, and with ErrNodeCacheUnsupported for a tree too deep to cache. It
// must not be called while the key is signing.
func (sk *PrivateKey) BuildNodeCache() error {
	if sk.cache != nil || !sk.structure.cacheable() {
		return nil
	}

	c, err := newNodeCache(
		&sk.pub.pkSeed, &sk.skSeed, sk.structure, cacheBottomLevels,
	)
	if err != nil {
		return err
	}
	if c.root() != sk.pub.sfRoot {
		return ErrNodeCacheMismatch
	}
	sk.cache = c

	return nil
}
