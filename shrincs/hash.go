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

func wotsCPRFAddr(height uint8, index uint64, s Structure,
	chain uint32) address {

	word1 := uint32(s.Shape)<<24 | uint32(s.Depth)<<16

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

// maxPaddedInput is the size of maxTweakInput once the SHA-256 padding (a
// 0x80 byte, zeros and the 8-byte bit length) rounds it up to whole blocks.
const maxPaddedInput = (maxTweakInput + 9 + sha256.BlockSize - 1) /
	sha256.BlockSize * sha256.BlockSize

// sha256Magic and sha256StateSize describe the serialized SHA-256 state the
// standard library produces: a 4-byte magic, the eight big-endian chaining
// words, the 64-byte block buffer and the 8-byte length. The encoding is a
// compatibility promise of the standard library, since a state marshaled by
// one Go release must unmarshal in the next, so the chaining words always
// sit at bytes 4 through 35.
const (
	sha256Magic     = "sha\x03"
	sha256StateSize = len(sha256Magic) + sha256.Size + sha256.BlockSize + 8
)

// hasher evaluates the tweakable hash functions and PRF for one pk_seed.
// Every one of them hashes pk_seed || zeros(48) first, which is exactly one
// SHA-256 block, so the hasher saves the state after that block and
// restores it for each call. A hasher reuses its buffers and is not safe for
// concurrent use.
//
// The hasher pads each input itself and writes only whole blocks, then reads
// the digest out of the serialized state rather than calling Sum. A write of
// whole blocks to a digest with an empty buffer goes straight to the block
// function, and with the padding already absorbed the chaining words are the
// digest. That skips Sum's copy of the digest, its second write of the
// padding, and the buffering of a partial block, which together cost more
// than the compression they wrap.
type hasher struct {
	w        hash.Hash
	restore  encoding.BinaryUnmarshaler
	save     encoding.BinaryAppender
	midstate [sha256StateSize]byte
	buf      [maxPaddedInput]byte
	state    [sha256StateSize]byte

	// chaining holds the chaining words of the midstate, and lanes the
	// inputs and outputs of compress.
	chaining [8]uint32
	lanes    lanes
}

// newHasher returns a hasher keyed to pkSeed.
func newHasher(pkSeed *node) *hasher {
	h := sha256.New()

	// The standard library's SHA-256 always implements these, so the
	// assertions cannot fail and the error is always nil.
	t := &hasher{
		w:       h,
		restore: h.(encoding.BinaryUnmarshaler),
		save:    h.(encoding.BinaryAppender),
	}

	// The first block is pk_seed || zeros(48). The buffer is still all
	// zeros, so it serves as that block without another allocation.
	copy(t.buf[:], pkSeed[:])
	h.Write(t.buf[:sha256.BlockSize])
	clear(t.buf[:n])

	midstate, _ := t.save.AppendBinary(t.midstate[:0])

	// finish depends on the layout of the serialized state, so check it
	// once here rather than return a wrong digest.
	if len(midstate) != sha256StateSize ||
		string(midstate[:len(sha256Magic)]) != sha256Magic {

		panic("shrincs: unexpected SHA-256 state encoding")
	}
	for i := range t.chaining {
		t.chaining[i] = binary.BigEndian.Uint32(
			midstate[len(sha256Magic)+4*i:],
		)
	}

	return t
}

// finish restores the midstate, absorbs buf[:size] and returns the first 16
// bytes of the digest.
//
// Since pad leaves whole blocks and the midstate has an empty buffer, the
// write goes straight to the block function and leaves nothing buffered.
// After the last padded block the chaining words are the digest, and its
// first n bytes are the first four words, which the serialized state holds
// in big-endian order right after the magic. The body is kept in one
// function, and fChain and compress repeat it, because moving it into a helper
// the compiler will not inline measured about 6 ns slower on F, a sixth of its
// cost.
func (t *hasher) finish(size int) node {
	padded := t.pad(size)

	// The midstate came from the same type, so UnmarshalBinary cannot
	// fail, and AppendBinary never fails.
	if err := t.restore.UnmarshalBinary(t.midstate[:]); err != nil {
		panic(err)
	}
	t.w.Write(t.buf[:padded])
	state, _ := t.save.AppendBinary(t.state[:0])

	var out node
	copy(out[:], state[len(sha256Magic):])

	return out
}

// pad appends the SHA-256 padding to buf[:size] and returns the padded
// length, a whole number of blocks. The padding is the one Sum would add: a
// 0x80 byte, zeros, and the bit length of everything hashed, which counts
// the 64-byte pk_seed block as well as the input.
func (t *hasher) pad(size int) int {
	padded := (size + 9 + sha256.BlockSize - 1) &^ (sha256.BlockSize - 1)
	t.buf[size] = 0x80
	clear(t.buf[size+1 : padded-8])
	binary.BigEndian.PutUint64(
		t.buf[padded-8:padded], uint64(sha256.BlockSize+size)*8,
	)

	return padded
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

// fChain applies F to x for each step from start up to stop, with the step
// written into the last payload word of adrs, and returns the chain value
// at step stop. Both WOTS chain address types keep the step there, so for
// either one this equals calling f once per step with that address. The
// address prefix and the padding do not change along a chain, so they are
// written to the buffer once, and each step rewrites only the step word and
// the node. The step word of adrs itself is left unchanged.
func (t *hasher) fChain(adrs *address, x node, start, stop uint32) node {
	copy(t.buf[:], adrs[:])
	padded := t.pad(addressSize + n)

	for j := start; j < stop; j++ {
		binary.BigEndian.PutUint32(t.buf[addressSize-4:addressSize], j)
		copy(t.buf[addressSize:], x[:])

		// This is the body of finish, repeated for the reason given
		// there.
		if err := t.restore.UnmarshalBinary(t.midstate[:]); err != nil {
			panic(err)
		}
		t.w.Write(t.buf[:padded])
		state, _ := t.save.AppendBinary(t.state[:0])
		copy(x[:], state[len(sha256Magic):])
	}

	return x
}

// h2 is the tweakable hash H on a pair of child nodes.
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
// is never copied to prepend its prefixes. The outer hash has a fixed
// 84-byte input, so it is assembled on the stack and hashed in one call.
func hMsgSL(r, pkSeed, slRoot *node, msg [][]byte) [32]byte {
	var outer [2*n + sha256.Size + 4]byte
	copy(outer[:], r[:])
	copy(outer[n:], pkSeed[:])

	inner := sha256.New()
	inner.Write(r[:])
	inner.Write(pkSeed[:])
	inner.Write(slRoot[:])
	writeAll(inner, msg)
	inner.Sum(outer[2*n : 2*n])

	return sha256.Sum256(outer[:])
}

// leafPosition serializes a leaf height and index as the 9 bytes the
// stateful message functions absorb.
func leafPosition(height uint8, index uint64) [9]byte {
	var leaf [9]byte
	leaf[0] = height
	binary.BigEndian.PutUint64(leaf[1:], index)

	return leaf
}

// hMsgSF is H_msg_sf. As in hMsgSL, the fixed 89-byte outer input is
// assembled on the stack and hashed in one call.
func hMsgSF(r, pkSeed, sfRoot *node, height uint8, index uint64,
	msg [][]byte) [32]byte {

	leaf := leafPosition(height, index)

	var outer [2*n + sha256.Size + len(leaf)]byte
	copy(outer[:], r[:])
	copy(outer[n:], pkSeed[:])
	copy(outer[2*n+sha256.Size:], leaf[:])

	inner := sha256.New()
	inner.Write(r[:])
	inner.Write(pkSeed[:])
	inner.Write(sfRoot[:])
	inner.Write(leaf[:])
	writeAll(inner, msg)
	inner.Sum(outer[2*n : 2*n])

	return sha256.Sum256(outer[:])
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
