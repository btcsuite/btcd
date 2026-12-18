package shrincs

import (
	"errors"
	"sync"
)

// The stateful signer in this package recomputes the whole FXMSS tree for
// every signature, so a balanced tree of depth d costs 2^d leaf key
// generations per signature. A node cache removes that cost. For each
// balanced part of the layout it keeps the top of that part, and the one
// bottom subtree that holds the leaf in use, so that a signature reads its
// authentication path from memory. Once signing reaches the upper half of
// a bottom subtree, the next one is built in the background, so a signer
// that uses its counters in order never waits for a rebuild; a signer that
// jumps to another bottom subtree rebuilds it inline. Every node outside a
// balanced part, of which a layout has few, is kept as well.
//
// The cache holds public tree nodes only, never secret key material, and it
// never changes a signature: a cached key and an uncached key produce the
// same bytes for the same inputs.

const (
	// cacheBottomLevels is the height of the bottom subtree a node cache
	// keeps in full. Building a bottom subtree costs 2^cacheBottomLevels
	// leaves, paid in the background for the next subtree in order and
	// inline by a signature that jumps elsewhere.
	cacheBottomLevels = 10

	// cacheMaxTopLevels bounds the top part of a node cache, which holds
	// 2^(levels+1) nodes of 16 bytes. A balanced part deeper than
	// cacheBottomLevels+cacheMaxTopLevels cannot be cached, and at that
	// depth could not be generated in the first place.
	cacheMaxTopLevels = 20
)

// ErrNodeCacheUnsupported is returned when a node cache is requested for a
// layout with a balanced part that is too deep to hold one.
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

// WithNodeCache makes GenerateKey keep the nodes of the FXMSS tree that
// stateful signing needs, so that a stateful signature no longer recomputes
// the tree. Key generation already computes these nodes, so the option
// costs memory and no extra time. It fails with ErrNodeCacheUnsupported for
// a layout with a balanced part too deep to cache.
func WithNodeCache() KeyOption {
	return func(o *keyOptions) {
		o.nodeCache = true
	}
}

// nodePos is the position of a node in the whole FXMSS tree.
type nodePos struct {
	depth uint8
	index uint64
}

// nodeCache holds the FXMSS nodes that a stateful signature reads its
// authentication path from.
type nodeCache struct {
	mu sync.Mutex

	// root is the root of the whole tree.
	root node

	// fixed holds every node that is not inside a balanced part of the
	// layout: the children of each join and of each step of an
	// unbalanced part, the roots of the balanced parts among them.
	fixed map[nodePos]node

	// balanced holds the cache of each balanced part deeper than zero,
	// keyed by the position of its root.
	balanced map[nodePos]*balancedCache
}

// balancedCache holds the nodes of one balanced part of a layout.
type balancedCache struct {
	// rootIndex and rootDepth are the position of the part's root in the
	// whole tree, and levels is the depth of the part.
	rootIndex uint64
	rootDepth uint8
	levels    uint8

	// split is the depth, within the part, of the roots of its bottom
	// subtrees.
	split uint8

	// bottom is the height of a bottom subtree.
	bottom uint8

	// top[d][i] is the node at depth d and index i of the part, for d up
	// to split.
	top [][]node

	// sub[k][i] is the node at depth split+k of the bottom subtree
	// subIndex, with i counted from that subtree's left edge. A new
	// cache holds bottom subtree zero, where the state counter starts.
	sub      [][]node
	subIndex uint64

	// next, if set, is a build of bottom subtree subIndex+1 running in
	// the background, started once signing reached the upper half of the
	// current subtree. At most one runs at a time.
	next *subtreeBuild
}

// subtreeBuild is a bottom subtree being built in the background. done
// receives its rows once, and has room for them, so the builder never
// blocks even if the cache abandons the build.
type subtreeBuild struct {
	subIndex uint64
	done     chan [][]node
}

// cacheable reports whether a node cache does anything for t. A tree of
// depth zero has no stateful leaves to sign with.
func (t Tree) cacheable() bool {
	return t.depth > 0
}

// fxmssSubtree computes every node of the balanced subtree whose root is at
// (rootIndex, rootDepth) of the whole tree and whose leaves are at leafDepth,
// the leaves on all CPUs. Row k of the result holds the 2^k nodes at depth
// rootDepth+k, left to right.
func fxmssSubtree(pkSeed *node, ls *leafSecret, rootIndex uint64, rootDepth,
	leafDepth uint8) [][]node {

	levels := leafDepth - rootDepth
	rows := make([][]node, levels+1)

	leafHeight := FXMSSHeight - leafDepth
	first := rootIndex << levels
	rows[levels] = parLeaves(pkSeed, 1<<levels,
		func(t *hasher, i int) node {
			return t.wotsCPubKey(ls, leafHeight, first+uint64(i))
		},
	)

	t := newHasher(pkSeed)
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

// newBalancedCache builds the cache of a balanced part of the given depth
// whose root is at (index, depth) of the whole tree, keeping bottom subtrees
// of the given height out of its top. It computes every leaf of the part
// once, on all CPUs.
//
// The bottom subtrees are built one after another, each with its leaves on
// all CPUs, rather than one subtree per CPU. One subtree per CPU leaves CPUs
// idle whenever a part has fewer bottom subtrees than CPUs, and a part of
// depth cacheBottomLevels or less has only one. For a part with many bottom
// subtrees the two orders take the same time.
func newBalancedCache(pkSeed *node, ls *leafSecret, index uint64, depth,
	levels, bottom uint8) (*balancedCache, error) {

	bottom = min(bottom, levels)
	split := levels - bottom
	if split > cacheMaxTopLevels {
		return nil, ErrNodeCacheUnsupported
	}

	roots := make([]node, 1<<split)
	var first [][]node
	for j := range roots {
		rows := fxmssSubtree(
			pkSeed, ls, index<<split|uint64(j), depth+split,
			depth+levels,
		)
		roots[j] = rows[0][0]
		if j == 0 {
			first = rows
		}
	}

	c := &balancedCache{
		rootIndex: index,
		rootDepth: depth,
		levels:    levels,
		split:     split,
		bottom:    bottom,
		top:       make([][]node, split+1),
		sub:       first,
	}
	c.top[split] = roots

	t := newHasher(pkSeed)
	for d := int(split) - 1; d >= 0; d-- {
		c.top[d] = t.fxmssFold(c.top[d+1], index<<d, depth+uint8(d))
	}

	return c, nil
}

// buildSub computes every node of bottom subtree subIndex of the part. It
// reads only fields that never change after the cache is built, so it may
// run beside a signature.
func (c *balancedCache) buildSub(pkSeed *node, ls *leafSecret,
	subIndex uint64) [][]node {

	return fxmssSubtree(
		pkSeed, ls, c.rootIndex<<c.split|subIndex,
		c.rootDepth+c.split, c.rootDepth+c.levels,
	)
}

// authPath writes the part of an authentication path that lies inside the
// balanced part into path, lowest sibling first, for the leaf at index of
// the whole tree. It rebuilds the cached bottom subtree first if the leaf is
// outside it, with the leaves on all CPUs.
func (c *balancedCache) authPath(path []byte, pkSeed *node, ls *leafSecret,
	index uint64) {

	// A shift by 64 yields zero, so the mask is all ones at depth 64.
	local := index & (1<<c.levels - 1)

	subIndex := local >> c.bottom
	if c.subIndex != subIndex {
		if c.next != nil && c.next.subIndex == subIndex {
			c.sub = <-c.next.done
		} else {
			c.sub = c.buildSub(pkSeed, ls, subIndex)
		}
		c.subIndex = subIndex
		c.next = nil
	}

	// Once signing reaches the upper half of a bottom subtree, build the
	// next one in the background, so that a signer moving through the
	// counters in order never waits for a rebuild. A signer that jumps
	// elsewhere abandons the build.
	half := uint64(1) << c.bottom >> 1
	lastSub := uint64(1)<<c.split - 1
	if c.next == nil && subIndex < lastSub && half > 0 &&
		local&(1<<c.bottom-1) >= half {

		b := &subtreeBuild{
			subIndex: subIndex + 1,
			done:     make(chan [][]node, 1),
		}
		go func() {
			b.done <- c.buildSub(pkSeed, ls, b.subIndex)
		}()
		c.next = b
	}

	for level := range c.levels {
		depth := c.levels - level
		sibling := (local >> level) ^ 1

		var x *node
		if depth > c.split {
			k := depth - c.split
			x = &c.sub[k][sibling-subIndex<<k]
		} else {
			x = &c.top[depth][sibling]
		}
		copy(path[int(level)*n:], x[:])
	}
}

// newNodeCache builds the node cache of the layout tr, giving the bottom
// subtrees of its balanced parts the given height. It computes every leaf of
// the tree once.
func newNodeCache(pkSeed *node, ls *leafSecret, tr *Tree,
	bottom uint8) (*nodeCache, error) {

	c := &nodeCache{
		fixed:    make(map[nodePos]node),
		balanced: make(map[nodePos]*balancedCache),
	}

	root, err := c.build(newHasher(pkSeed), pkSeed, ls, tr, 0, 0, bottom)
	if err != nil {
		return nil, err
	}
	c.root = root

	return c, nil
}

// build fills the cache for the layout tr placed with its root at (index,
// depth) of the whole tree, and returns that root.
func (c *nodeCache) build(t *hasher, pkSeed *node, ls *leafSecret, tr *Tree,
	index uint64, depth, bottom uint8) (node, error) {

	if tr.depth == 0 {
		return t.wotsCPubKey(ls, FXMSSHeight-depth, index), nil
	}

	if tr.kind == kindBalanced {
		bc, err := newBalancedCache(
			pkSeed, ls, index, depth, tr.depth, bottom,
		)
		if err != nil {
			return node{}, err
		}
		c.balanced[nodePos{depth, index}] = bc

		return bc.top[0][0], nil
	}

	// An unbalanced part's leaves are computed on all CPUs, as without a
	// cache, and every node beside its spine is kept.
	if tr.kind == kindUnbalanced && tr.depth > 1 {
		leaves, spine := unbalancedNodes(
			pkSeed, ls, tr.depth, index, depth,
		)
		for k := range tr.depth {
			left := nodePos{depth + k + 1, index << (k + 1)}
			c.fixed[left] = spine[k+1]
			c.fixed[nodePos{left.depth, left.index | 1}] = leaves[k]
		}

		return spine[0], nil
	}

	l, r := tr.children()
	left, err := c.build(t, pkSeed, ls, &l, index<<1, depth+1, bottom)
	if err != nil {
		return node{}, err
	}
	right, err := c.build(t, pkSeed, ls, &r, index<<1+1, depth+1, bottom)
	if err != nil {
		return node{}, err
	}
	c.fixed[nodePos{depth + 1, index << 1}] = left
	c.fixed[nodePos{depth + 1, index<<1 + 1}] = right

	adrs := fxmssTreeAddr(FXMSSHeight-depth, index)

	return t.h2(&adrs, &left, &right), nil
}

// authPath appends the authentication path of leaf to sig. The leaf must be
// one that tr.Leaf returned, and tr the layout the cache was built for.
func (c *nodeCache) authPath(sig []byte, pkSeed *node, ls *leafSecret,
	tr *Tree, leaf Leaf) []byte {

	c.mu.Lock()
	defer c.mu.Unlock()

	// The walk from the root meets the siblings in the reverse of the
	// order a signature lists them, so they are written into place from
	// the end of the path backwards.
	start := len(sig)
	sig = append(sig, make([]byte, int(leaf.depth)*n)...)
	path := sig[start:]

	var (
		cur   = *tr
		index uint64
	)
	for depth := uint8(0); depth < leaf.depth; depth++ {
		// The rest of the path lies inside a balanced part, which
		// keeps its own nodes.
		if cur.kind == kindBalanced {
			bc := c.balanced[nodePos{depth, index}]
			bc.authPath(path, pkSeed, ls, leaf.index)

			break
		}

		// A shift by 64 or more yields zero, which is the left turn
		// that every step above the top bit of the index is.
		l, r := cur.children()
		sibling := nodePos{depth + 1, index<<1 + 1}
		cur, index = l, index<<1
		if leaf.index>>(leaf.depth-depth-1)&1 == 1 {
			sibling.index, index = index, index+1
			cur = r
		}

		x := c.fixed[sibling]
		copy(path[int(leaf.depth-depth-1)*n:], x[:])
	}

	return sig
}

// BuildNodeCache computes and attaches the node cache that WithNodeCache
// describes to a key that does not have one, such as a key returned by
// ParsePrivateKey. It costs as much as generating the key. It checks the
// computed root against the key and fails with ErrNodeCacheMismatch if they
// differ, and with ErrNodeCacheUnsupported for a layout with a balanced part
// too deep to cache. It must not be called while the key is signing.
func (sk *PrivateKey) BuildNodeCache() error {
	if sk.cache != nil || !sk.tree.cacheable() {
		return nil
	}

	c, err := newNodeCache(
		&sk.pub.pkSeed, &sk.leaf, &sk.tree, cacheBottomLevels,
	)
	if err != nil {
		return err
	}
	if c.root != sk.pub.sfRoot {
		return ErrNodeCacheMismatch
	}
	sk.cache = c

	return nil
}
