package shrincs

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding"
	"encoding/binary"
	"hash"
)

// address is a serialized 22-byte ADRS: a one-byte height, an eight-byte
// index, a one-byte type, and three four-byte payload words, all big-endian.
type address [addressSize]byte

// newAddress serializes an address from its common prefix, type and payload
// words.
func newAddress(height uint8, index uint64, typ uint8,
	word1, word2, word3 uint32) address {

	var a address
	a[0] = height
	binary.BigEndian.PutUint64(a[1:9], index)
	a[9] = typ
	binary.BigEndian.PutUint32(a[10:14], word1)
	binary.BigEndian.PutUint32(a[14:18], word2)
	binary.BigEndian.PutUint32(a[18:22], word3)

	return a
}

// Constructors for each stateless address type.

func wotsTWHashAddr(layer uint8, tree uint64, keypair, chain,
	step uint32) address {

	return newAddress(layer, tree, slWOTSTWHash, keypair, chain, step)
}

func wotsTWPRFAddr(layer uint8, tree uint64, keypair, chain uint32) address {
	return newAddress(layer, tree, slWOTSTWPRF, keypair, chain, 0)
}

func wotsTWPKAddr(layer uint8, tree uint64, keypair uint32) address {
	return newAddress(layer, tree, slWOTSTWPK, keypair, 0, 0)
}

func xmssTreeAddr(layer uint8, tree uint64, height, index uint32) address {
	return newAddress(layer, tree, slXMSSTree, 0, height, index)
}

func forsTreeAddr(layer uint8, tree uint64, keypair, height,
	index uint32) address {

	return newAddress(layer, tree, slFORSTree, keypair, height, index)
}

func forsRootsAddr(layer uint8, tree uint64, keypair uint32) address {
	return newAddress(layer, tree, slFORSRoots, keypair, 0, 0)
}

func forsPRFAddr(layer uint8, tree uint64, keypair, index uint32) address {
	return newAddress(layer, tree, slFORSPRF, keypair, 0, index)
}

// Constructors for each stateful address type. On this path the height and
// index of the prefix name an FXMSS node.

func wotsCHashAddr(height uint8, index uint64, chain, step uint32) address {
	return newAddress(height, index, sfWOTSCHash, 0, chain, step)
}

func wotsCPRFAddr(height uint8, index uint64, balanced bool, depth uint8,
	chain uint32) address {

	var word1 uint32
	if balanced {
		word1 = 1 << 24
	}
	word1 |= uint32(depth) << 16

	return newAddress(height, index, sfWOTSCPRF, word1, chain, 0)
}

func wotsCPKAddr(height uint8, index uint64) address {
	return newAddress(height, index, sfWOTSCPK, 0, 0, 0)
}

func wotsCGrindAddr(height uint8, index uint64) address {
	return newAddress(height, index, sfWOTSCGrind, 0, 0, 0)
}

func fxmssTreeAddr(height uint8, index uint64) address {
	return newAddress(height, index, sfFXMSSTree, 0, 0, 0)
}

// node is a 16-byte hash value: a chain element, tree node or root.
type node [n]byte

// maxTweakInput is the largest input any tweakable hash absorbs after the
// padded pk_seed block: an address followed by WOTS-TW chain tips.
const maxTweakInput = addressSize + wotsTWChainsSize

// hasher evaluates the tweakable hash functions and PRF for one pk_seed.
// Every one of them hashes pk_seed || zeros(48) first, which is exactly one
// SHA-256 block, so the hasher saves the state after that block and
// restores it for each call. A hasher reuses its buffers and is not safe for
// concurrent use.
type hasher struct {
	h        hash.Hash
	midstate []byte
	buf      [maxTweakInput]byte
	sum      [sha256.Size]byte
}

// newHasher returns a hasher keyed to pkSeed.
func newHasher(pkSeed *node) *hasher {
	h := sha256.New()
	h.Write(pkSeed[:])
	h.Write(make([]byte, 64-n))

	// The standard library's SHA-256 always implements these, so the
	// assertion cannot fail and the error is always nil.
	midstate, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		panic(err)
	}

	return &hasher{h: h, midstate: midstate}
}

// finish restores the midstate, absorbs buf[:size] and returns the first 16
// bytes of the digest.
func (t *hasher) finish(size int) node {
	// The midstate came from MarshalBinary on the same type, so
	// UnmarshalBinary cannot fail.
	err := t.h.(encoding.BinaryUnmarshaler).UnmarshalBinary(t.midstate)
	if err != nil {
		panic(err)
	}
	t.h.Write(t.buf[:size])
	t.h.Sum(t.sum[:0])

	var out node
	copy(out[:], t.sum[:n])

	return out
}

// tweak computes sha256(pk_seed || zeros(48) || adrs || m)[:16]. This one
// function is F, H, T_sl, T_sf, T_k and PRF: they differ only in the address
// type and the length of m.
func (t *hasher) tweak(adrs *address, m []byte) node {
	copy(t.buf[:], adrs[:])
	copy(t.buf[addressSize:], m)

	return t.finish(addressSize + len(m))
}

// f is the tweakable hash F on a single node.
func (t *hasher) f(adrs *address, m *node) node {
	return t.tweak(adrs, m[:])
}

// h is the tweakable hash H on a pair of child nodes.
func (t *hasher) h2(adrs *address, left, right *node) node {
	copy(t.buf[:], adrs[:])
	copy(t.buf[addressSize:], left[:])
	copy(t.buf[addressSize+n:], right[:])

	return t.finish(addressSize + 2*n)
}

// prf derives a secret node from skSeed under adrs.
func (t *hasher) prf(adrs *address, skSeed *node) node {
	return t.tweak(adrs, skSeed[:])
}

// hGrind is H_grind: it hashes the leading 10 bytes of adrs, the message
// digest, eight zero bytes and the big-endian counter.
func (t *hasher) hGrind(adrs *address, digest *[32]byte, counter uint16) node {
	copy(t.buf[:], adrs[:grindAddrSize])
	copy(t.buf[grindAddrSize:], digest[:])
	clear(t.buf[grindAddrSize+32 : grindAddrSize+40])
	binary.BigEndian.PutUint16(t.buf[grindAddrSize+40:], counter)

	return t.finish(grindAddrSize + 42)
}

// writeAll absorbs each part into h in order.
func writeAll(h hash.Hash, parts [][]byte) {
	for _, p := range parts {
		h.Write(p)
	}
}

// hMsgSL is H_msg_sl. The message is given as parts so that a long message
// is never copied to prepend its prefixes.
func hMsgSL(r, pkSeed, slRoot *node, msg [][]byte) [32]byte {
	inner := sha256.New()
	inner.Write(r[:])
	inner.Write(pkSeed[:])
	inner.Write(slRoot[:])
	writeAll(inner, msg)

	outer := sha256.New()
	outer.Write(r[:])
	outer.Write(pkSeed[:])
	outer.Write(inner.Sum(nil))
	outer.Write(make([]byte, 4))

	var out [32]byte
	outer.Sum(out[:0])

	return out
}

// leafPosition serializes a leaf height and index as the 9 bytes the
// stateful message functions absorb.
func leafPosition(height uint8, index uint64) [9]byte {
	var leaf [9]byte
	leaf[0] = height
	binary.BigEndian.PutUint64(leaf[1:], index)

	return leaf
}

// hMsgSF is H_msg_sf.
func hMsgSF(r, pkSeed, sfRoot *node, height uint8, index uint64,
	msg [][]byte) [32]byte {

	leaf := leafPosition(height, index)

	inner := sha256.New()
	inner.Write(r[:])
	inner.Write(pkSeed[:])
	inner.Write(sfRoot[:])
	inner.Write(leaf[:])
	writeAll(inner, msg)

	outer := sha256.New()
	outer.Write(r[:])
	outer.Write(pkSeed[:])
	outer.Write(inner.Sum(nil))
	outer.Write(leaf[:])

	var out [32]byte
	outer.Sum(out[:0])

	return out
}

// prfMsgSL is PRF_msg_sl. HMAC zero-pads a key shorter than the block, which
// is the padding the specification's hmac_sha256 applies.
func prfMsgSL(skPRF, optRand *node, msg [][]byte) node {
	mac := hmac.New(sha256.New, skPRF[:])
	mac.Write(optRand[:])
	writeAll(mac, msg)

	var out node
	copy(out[:], mac.Sum(nil))

	return out
}

// prfMsgSF is PRF_msg_sf, keyed with sk_prf followed by 48 0xff bytes so that
// its key never equals the PRF_msg_sl key.
func prfMsgSF(skPRF, pkSeed *node, height uint8, index uint64,
	msg [][]byte) node {

	var key [64]byte
	copy(key[:], skPRF[:])
	for i := n; i < len(key); i++ {
		key[i] = 0xff
	}

	leaf := leafPosition(height, index)

	mac := hmac.New(sha256.New, key[:])
	mac.Write(pkSeed[:])
	mac.Write(leaf[:])
	writeAll(mac, msg)

	var out node
	copy(out[:], mac.Sum(nil))

	return out
}
