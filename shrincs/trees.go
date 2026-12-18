package shrincs

// This file holds the Merkle tree constructions: the XMSS trees of the
// stateless hypertree, the FXMSS tree of the stateful path, and the FORS
// forest.

// xmssRootFromSig recovers the root of the XMSS tree at (layer, tree) from a
// signature of sphxXMSSSignatureSize bytes.
func (t *hasher) xmssRootFromSig(keypair uint32, sig []byte, msg *node,
	layer uint8, tree uint64) node {

	x := t.wotsTWPubKeyFromSig(
		sig[:wotsTWChainsSize], msg, layer, tree, keypair,
	)
	auth := sig[wotsTWChainsSize:]
	for k := range uint32(sphxXMSSHeight) {
		adrs := xmssTreeAddr(layer, tree, k+1, keypair>>(k+1))
		sibling := node(auth[k*n : (k+1)*n])
		if (keypair>>k)&1 == 1 {
			x = t.h2(&adrs, &sibling, &x)
		} else {
			x = t.h2(&adrs, &x, &sibling)
		}
	}

	return x
}

// hypertreeRoot recovers the hypertree root from a signature of
// hypertreeSignatureSize bytes.
func (t *hasher) hypertreeRoot(msg *node, sig []byte, tree uint64,
	leaf uint32) node {

	m := *msg
	for j := range uint8(sphxLayerCount) {
		layerSig := sig[int(j)*sphxXMSSSignatureSize:][:sphxXMSSSignatureSize]
		m = t.xmssRootFromSig(leaf, layerSig, &m, j, tree)
		leaf = uint32(tree & (1<<sphxXMSSHeight - 1))
		tree >>= sphxXMSSHeight
	}

	return m
}

// fxmssNode computes the root of the layout tr, placed with its root at
// (index, depth) of the whole FXMSS tree. The height of a node is
// FXMSSHeight minus its depth. A balanced part no deeper than a bottom
// subtree of the node cache is built by fxmssSubtree, with its leaves on all
// CPUs, and a deeper one is split until its parts are that shallow, so that
// no more than 2^cacheBottomLevels leaves are held at once.
func (t *hasher) fxmssNode(pkSeed *node, ls *leafSecret, tr *Tree,
	index uint64, depth uint8) node {

	height := FXMSSHeight - depth
	if tr.depth == 0 {
		return t.wotsCPubKey(ls, height, index)
	}
	if tr.kind == kindBalanced && tr.depth <= cacheBottomLevels {
		rows := fxmssSubtree(pkSeed, ls, index, depth, depth+tr.depth)
		return rows[0][0]
	}
	if tr.kind == kindUnbalanced && tr.depth > 1 {
		_, spine := unbalancedNodes(pkSeed, ls, tr.depth, index, depth)
		return spine[0]
	}

	l, r := tr.children()
	left := t.fxmssNode(pkSeed, ls, &l, index<<1, depth+1)
	right := t.fxmssNode(pkSeed, ls, &r, index<<1+1, depth+1)
	adrs := fxmssTreeAddr(height, index)

	return t.h2(&adrs, &left, &right)
}

// unbalancedNodes computes the nodes of an unbalanced part of the given
// depth whose root sits at (index, depth) of the whole tree. Its partDepth+1
// leaves are computed on all CPUs, and then folded up the spine on one.
// leaves[k], for k below partDepth, is the right leaf at relative depth k+1,
// and spine[k] is the left node at relative depth k, so spine[0] is the
// part's root and spine[partDepth] its bottom-left leaf. These are the nodes
// fxmssNode's recursion computes.
func unbalancedNodes(pkSeed *node, ls *leafSecret, partDepth uint8,
	index uint64, depth uint8) ([]node, []node) {

	// Leaf k below partDepth is the right child at relative depth k+1, and
	// leaf partDepth is the bottom-left one, as Tree.leafAt numbers them.
	leaves := parLeaves(pkSeed, int(partDepth)+1,
		func(t *hasher, k int) node {
			if k == int(partDepth) {
				return t.wotsCPubKey(
					ls, FXMSSHeight-depth-partDepth,
					index<<partDepth,
				)
			}

			return t.wotsCPubKey(
				ls, FXMSSHeight-depth-uint8(k)-1,
				index<<(k+1)|1,
			)
		},
	)

	t := newHasher(pkSeed)
	spine := make([]node, int(partDepth)+1)
	// The copy goes through a local because Goose, which translates this
	// package for the Lean proofs, refuses a direct element-to-element copy
	// of arrays.
	leaf := leaves[partDepth]
	spine[partDepth] = leaf
	for k := int(partDepth) - 1; k >= 0; k-- {
		// The spine node at relative depth k is the left child of
		// position index<<k, and the leaf beside it the right child.
		adrs := fxmssTreeAddr(FXMSSHeight-depth-uint8(k), index<<k)
		spine[k] = t.h2(&adrs, &spine[k+1], &leaves[k])
	}

	return leaves[:partDepth], spine
}

// fxmssAuthPath appends the authentication path of leaf to sig, computing
// every sibling from the leaf secret. The leaf must be one that tr.Leaf
// returned.
func (t *hasher) fxmssAuthPath(sig []byte, pkSeed *node, ls *leafSecret,
	tr *Tree, leaf Leaf) []byte {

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
	for depth := range leaf.depth {
		l, r := cur.children()

		// A shift by 64 or more yields zero, which is the left turn
		// that every step above the top bit of the index is.
		var sibling node
		if leaf.index>>(leaf.depth-depth-1)&1 == 0 {
			sibling = t.fxmssNode(
				pkSeed, ls, &r, index<<1+1, depth+1,
			)
			cur, index = l, index<<1
		} else {
			sibling = t.fxmssNode(
				pkSeed, ls, &l, index<<1, depth+1,
			)
			cur, index = r, index<<1+1
		}

		copy(path[int(leaf.depth-depth-1)*n:], sibling[:])
	}

	return sig
}

// fxmssRootFromSig recovers an FXMSS root from a signature whose length the
// caller has checked against the leaf height. It reports false if the
// WOTS+C counter is invalid.
func (t *hasher) fxmssRootFromSig(index uint64, height uint8, sig []byte,
	digest *[32]byte) (node, bool) {

	x, ok := t.wotsCPubKeyFromSig(
		sig[:2+wotsCChainsSize], digest, height, index,
	)
	if !ok {
		return node{}, false
	}

	auth := sig[2+wotsCChainsSize:]
	depth := FXMSSHeight - height
	for level := range depth {
		ancestor := index >> level
		adrs := fxmssTreeAddr(height+level+1, ancestor>>1)
		sibling := node(auth[int(level)*n:][:n])
		if ancestor&1 == 0 {
			x = t.h2(&adrs, &x, &sibling)
		} else {
			x = t.h2(&adrs, &sibling, &x)
		}
	}

	return x, true
}

// forsPubKeyFromSig recovers a FORS public key from a signature of
// forsSignatureSize bytes.
func (t *hasher) forsPubKeyFromSig(sig []byte, digest []byte, layer uint8,
	tree uint64, keypair uint32) node {

	var idx [sphxFORSCount]uint32
	base2b(digest, sphxFORSHeight, idx[:])

	// The trees are independent, so climb laneCount of them at a time.
	l := &t.lanes
	prefix := forsTreeAddr(layer, tree, keypair, 0, 0)
	l.setPrefix(&prefix)

	var roots [sphxFORSCount * n]byte
	for base := 0; base < sphxFORSCount; base += laneCount {
		count := min(laneCount, sphxFORSCount-base)

		for i := range count {
			f := base + i
			leaf := uint32(f)<<sphxFORSHeight + idx[f]
			sk := (*node)(sig[f*forsTreeSigSize:])
			l.set(i, 0, leaf, sk, nil)
		}
		t.compress(count)

		for j := range sphxFORSHeight {
			for i := range count {
				f := base + i
				leaf := uint32(f)<<sphxFORSHeight + idx[f]
				left := l.out[i]
				right := node(
					sig[f*forsTreeSigSize+(j+1)*n:][:n],
				)
				if (leaf>>j)&1 == 1 {
					left, right = right, left
				}
				l.set(
					i, uint16(j+1), leaf>>(j+1), &left,
					&right,
				)
			}
			t.compress(count)
		}

		for i := range count {
			copy(roots[(base+i)*n:], l.out[i][:])
		}
	}

	adrs := forsRootsAddr(layer, tree, keypair)
	return t.tweak(&adrs, roots[:])
}

// forsTreeSigSize is the size of the part of a FORS signature that one FORS
// tree contributes: its secret leaf and the authentication path.
const forsTreeSigSize = n * (sphxFORSHeight + 1)

// authPath computes the node at (index, height) of a tree whose leaves leaf
// returns and whose inner nodes are hashed under the address adrs gives. On
// the way it writes into auth, at offset (h-1)*n, the sibling at height h-1
// of the path from leaf `target` up, for every height h up to height. The
// target must lie under the node. The branch on the target is on a public
// index, which the signature reveals.
func (t *hasher) authPath(auth []byte, index, height, target uint32,
	leaf func(i uint32) node, adrs func(height, index uint32) address) node {

	if height == 0 {
		return leaf(index)
	}

	left := t.authPath(auth, index<<1, height-1, target, leaf, adrs)
	right := t.authPath(auth, index<<1+1, height-1, target, leaf, adrs)
	switch target >> (height - 1) {
	case index << 1:
		copy(auth[(height-1)*n:], right[:])
	case index<<1 + 1:
		copy(auth[(height-1)*n:], left[:])
	}
	a := adrs(height, index)

	return t.h2(&a, &left, &right)
}

// forsTreeSign writes the signature of FORS tree i of FORS keypair `keypair`
// under the bottom-layer XMSS tree `tree` into out, which must be
// forsTreeSigSize bytes, and returns the tree's root. The signed leaf is
// given by its forest-wide index.
func (t *hasher) forsTreeSign(out []byte, skSeed *node, i, leaf uint32,
	tree uint64, keypair uint32) node {

	adrs := forsPRFAddr(0, tree, keypair, leaf)
	sk := t.prf(&adrs, skSeed)
	copy(out, sk[:])

	forsLeaf := func(x uint32) node {
		prfAdrs := forsPRFAddr(0, tree, keypair, x)
		sk := t.prf(&prfAdrs, skSeed)
		leafAdrs := forsTreeAddr(0, tree, keypair, 0, x)

		return t.f(&leafAdrs, &sk)
	}
	inner := func(height, index uint32) address {
		return forsTreeAddr(0, tree, keypair, height, index)
	}

	return t.authPath(out[n:], i, sphxFORSHeight, leaf, forsLeaf, inner)
}

// sphxSign writes the FORS and hypertree parts of an SLH-DSA signature, the
// sphxSignatureSize-n bytes after R, into sig. The FORS keypair is `keypair`
// of bottom-layer XMSS tree `tree`. top holds the leaves of the top layer's
// single XMSS tree, which every signature of a key shares.
//
// Once the tree and keypair indexes are known, no authentication path
// depends on the message, so every FORS tree and every XMSS leaf below the
// top layer is computed first on one pool of workers. The FORS units come
// first because each is a whole tree and the largest piece of work. The
// WOTS-TW signatures, which chain each layer's message from the root below,
// and the folds of the XMSS leaves are serial and cheap, and run
// afterwards.
func sphxSign(sig []byte, pkSeed, skSeed *node, forsDigest []byte,
	tree uint64, keypair uint32, top []node) {

	var idx [sphxFORSCount]uint32
	base2b(forsDigest, sphxFORSHeight, idx[:])

	// The tree and leaf of each hypertree layer: a layer's leaf is the low
	// bits of the tree index below it.
	var (
		trees  [sphxLayerCount]uint64
		leaves [sphxLayerCount]uint32
	)
	trees[0], leaves[0] = tree, keypair
	for j := 1; j < sphxLayerCount; j++ {
		leaves[j] = uint32(trees[j-1] & (1<<sphxXMSSHeight - 1))
		trees[j] = trees[j-1] >> sphxXMSSHeight
	}

	// The pool computes the leaves of every layer but the top one. The
	// top layer's tree index is always zero, since the digest gives only
	// the tree index bits of the layers below it.
	const xmssLeaves = 1 << sphxXMSSHeight
	forsSig := sig[:forsSignatureSize]
	nodes := parLeaves(
		pkSeed, sphxFORSCount+(sphxLayerCount-1)*xmssLeaves,
		func(t *hasher, i int) node {
			if i < sphxFORSCount {
				f := uint32(i)
				out := forsSig[i*forsTreeSigSize:][:forsTreeSigSize]

				return t.forsTreeSign(
					out, skSeed, f, f<<sphxFORSHeight+idx[f],
					tree, keypair,
				)
			}

			i -= sphxFORSCount
			j := i / xmssLeaves

			return t.wotsTWPubKey(
				skSeed, uint8(j), trees[j], uint32(i%xmssLeaves),
			)
		},
	)

	t := newHasher(pkSeed)

	var roots [sphxFORSCount * n]byte
	for i, root := range nodes[:sphxFORSCount] {
		copy(roots[i*n:], root[:])
	}
	adrs := forsRootsAddr(0, tree, keypair)
	m := t.tweak(&adrs, roots[:])

	ht := sig[forsSignatureSize:]
	for j := range uint8(sphxLayerCount) {
		layerSig := ht[int(j)*sphxXMSSSignatureSize:][:sphxXMSSSignatureSize]

		// The WOTS-TW signature is appended to an empty slice of the
		// layer's bytes, so it lands in place.
		t.wotsTWSign(layerSig[:0], &m, skSeed, j, trees[j], leaves[j])

		xl := top
		if j < sphxLayerCount-1 {
			xl = nodes[sphxFORSCount+int(j)*xmssLeaves:][:xmssLeaves]
		}
		m = t.authPath(
			layerSig[wotsTWChainsSize:], 0, sphxXMSSHeight, leaves[j],
			func(i uint32) node { return xl[i] },
			func(height, index uint32) address {
				return xmssTreeAddr(j, trees[j], height, index)
			},
		)
	}
}
