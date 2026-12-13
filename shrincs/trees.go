package shrincs

// This file holds the Merkle tree constructions: the XMSS trees of the
// stateless hypertree, the FXMSS tree of the stateful path, and the FORS
// forest.

// xmssNode computes the node at (index, height) of the XMSS tree at
// (layer, tree).
func (t *hasher) xmssNode(skSeed *node, index, height uint32, layer uint8,
	tree uint64) node {

	if height == 0 {
		return t.wotsTWPubKey(skSeed, layer, tree, index)
	}

	left := t.xmssNode(skSeed, index<<1, height-1, layer, tree)
	right := t.xmssNode(skSeed, index<<1+1, height-1, layer, tree)
	adrs := xmssTreeAddr(layer, tree, height, index)

	return t.h2(&adrs, &left, &right)
}

// xmssSign signs a 16-byte message with WOTS-TW keypair `keypair` of the
// XMSS tree at (layer, tree) and appends the authentication path.
func (t *hasher) xmssSign(sig []byte, msg, skSeed *node, keypair uint32,
	layer uint8, tree uint64) []byte {

	sig = t.wotsTWSign(sig, msg, skSeed, layer, tree, keypair)
	for j := range uint32(sphxXMSSHeight) {
		sibling := t.xmssNode(skSeed, (keypair>>j)^1, j, layer, tree)
		sig = append(sig, sibling[:]...)
	}

	return sig
}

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

// hypertreeSign signs a 16-byte message through every hypertree layer,
// starting from leaf `leaf` of bottom-layer tree `tree`.
func (t *hasher) hypertreeSign(sig []byte, msg, skSeed *node, tree uint64,
	leaf uint32) []byte {

	m := *msg
	for j := range uint8(sphxLayerCount) {
		start := len(sig)
		sig = t.xmssSign(sig, &m, skSeed, leaf, j, tree)
		m = t.xmssRootFromSig(leaf, sig[start:], &m, j, tree)
		leaf = uint32(tree & (1<<sphxXMSSHeight - 1))
		tree >>= sphxXMSSHeight
	}

	return sig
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
// FXMSSHeight minus its depth.
func (t *hasher) fxmssNode(ls *leafSecret, tr *Tree, index uint64,
	depth uint8) node {

	height := FXMSSHeight - depth
	if tr.depth == 0 {
		return t.wotsCPubKey(ls, height, index)
	}

	l, r := tr.children()
	left := t.fxmssNode(ls, &l, index<<1, depth+1)
	right := t.fxmssNode(ls, &r, index<<1+1, depth+1)
	adrs := fxmssTreeAddr(height, index)

	return t.h2(&adrs, &left, &right)
}

// fxmssAuthPath appends the authentication path of leaf to sig, computing
// every sibling from the leaf secret. The leaf must be one that tr.Leaf
// returned.
func (t *hasher) fxmssAuthPath(sig []byte, ls *leafSecret, tr *Tree,
	leaf Leaf) []byte {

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
			sibling = t.fxmssNode(ls, &r, index<<1+1, depth+1)
			cur, index = l, index<<1
		} else {
			sibling = t.fxmssNode(ls, &l, index<<1, depth+1)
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

// forsNode computes the FORS node at forest-wide (index, height) for FORS
// keypair `keypair` under the XMSS tree at (layer, tree).
func (t *hasher) forsNode(skSeed *node, index, height uint32, layer uint8,
	tree uint64, keypair uint32) node {

	if height == 0 {
		prfAdrs := forsPRFAddr(layer, tree, keypair, index)
		sk := t.prf(&prfAdrs, skSeed)
		leafAdrs := forsTreeAddr(layer, tree, keypair, 0, index)

		return t.f(&leafAdrs, &sk)
	}

	left := t.forsNode(skSeed, index<<1, height-1, layer, tree, keypair)
	right := t.forsNode(skSeed, index<<1+1, height-1, layer, tree, keypair)
	adrs := forsTreeAddr(layer, tree, keypair, height, index)

	return t.h2(&adrs, &left, &right)
}

// forsSign signs a FORS digest and appends the signature to sig.
func (t *hasher) forsSign(sig []byte, digest []byte, skSeed *node,
	layer uint8, tree uint64, keypair uint32) []byte {

	var idx [sphxFORSCount]uint32
	base2b(digest, sphxFORSHeight, idx[:])

	for i := range uint32(sphxFORSCount) {
		leaf := i<<sphxFORSHeight + idx[i]

		adrs := forsPRFAddr(layer, tree, keypair, leaf)
		sk := t.prf(&adrs, skSeed)
		sig = append(sig, sk[:]...)

		for j := range uint32(sphxFORSHeight) {
			sibling := t.forsNode(
				skSeed, (leaf>>j)^1, j, layer, tree, keypair,
			)
			sig = append(sig, sibling[:]...)
		}
	}

	return sig
}

// forsPubKeyFromSig recovers a FORS public key from a signature of
// forsSignatureSize bytes.
func (t *hasher) forsPubKeyFromSig(sig []byte, digest []byte, layer uint8,
	tree uint64, keypair uint32) node {

	var idx [sphxFORSCount]uint32
	base2b(digest, sphxFORSHeight, idx[:])

	var roots [sphxFORSCount * n]byte
	for i := range uint32(sphxFORSCount) {
		treeSig := sig[i*n*(sphxFORSHeight+1):]
		leaf := i<<sphxFORSHeight + idx[i]

		sk := node(treeSig[:n])
		leafAdrs := forsTreeAddr(layer, tree, keypair, 0, leaf)
		x := t.f(&leafAdrs, &sk)

		for j := range uint32(sphxFORSHeight) {
			adrs := forsTreeAddr(
				layer, tree, keypair, j+1, leaf>>(j+1),
			)
			sibling := node(treeSig[(j+1)*n : (j+2)*n])
			if (leaf>>j)&1 == 1 {
				x = t.h2(&adrs, &sibling, &x)
			} else {
				x = t.h2(&adrs, &x, &sibling)
			}
		}
		copy(roots[i*n:], x[:])
	}

	adrs := forsRootsAddr(layer, tree, keypair)
	return t.tweak(&adrs, roots[:])
}
