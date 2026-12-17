package shrincs

import "errors"

// ErrGrindExhausted is returned when no WOTS+C grinding counter maps a digest
// to an index set with the required sum. Each counter succeeds with
// probability about 1/65, so all 2**16 failing has probability below
// 2**-350; callers may treat it as unreachable.
var ErrGrindExhausted = errors.New("shrincs: WOTS+C grinding exhausted")

// chainEnds is the last step of every chain of a one-time key. Both schemes have
// the same chain length, and WOTS+C uses the first wotsCChainCount entries.
var chainEnds = func() (ends [wotsTWChainCount]uint32) {
	for i := range ends {
		ends[i] = 1<<wotsTWChainBits - 1
	}

	return ends
}()

// base2b decomposes x into len(out) groups of b bits each, most significant
// first. Bits missing past the end of x read as zero. It matches base_2b in
// the specification, and requires b <= 32.
func base2b(x []byte, b int, out []uint32) {
	var (
		j     int
		bits  int
		total uint64
	)
	for i := range out {
		for bits < b {
			var next byte
			if j < len(x) {
				next = x[j]
			}
			total = total<<8 | uint64(next)
			j++
			bits += 8
		}

		bits -= b
		out[i] = uint32(total >> bits)
		total &= 1<<bits - 1
	}
}

// wotsTWIndexes maps a 16-byte message to its WOTS-TW chain indexes: 32
// base-16 message digits followed by 3 base-16 checksum digits.
func wotsTWIndexes(msg *node) [wotsTWChainCount]uint32 {
	var idx [wotsTWChainCount]uint32
	base2b(msg[:], wotsTWChainBits, idx[:wotsTWChainCount1])

	checksum := uint32(wotsTWChecksumMax)
	for _, v := range idx[:wotsTWChainCount1] {
		checksum -= v
	}
	for i := range wotsTWChainCount2 {
		shift := wotsTWChainBits * i
		idx[wotsTWChainCount-1-i] = (checksum >> shift) &
			(1<<wotsTWChainBits - 1)
	}

	return idx
}

// wotsTWChain iterates a WOTS-TW chain from step start to step stop.
func (t *hasher) wotsTWChain(x node, start, stop uint32, layer uint8,
	tree uint64, keypair, chain uint32) node {

	adrs := wotsTWHashAddr(layer, tree, keypair, chain, 0)

	return t.fChain(&adrs, x, start, stop)
}

// wotsTWCompress hashes the chain tips of a WOTS-TW key into its public key.
func (t *hasher) wotsTWCompress(tips *[wotsTWChainsSize]byte, layer uint8,
	tree uint64, keypair uint32) node {

	adrs := wotsTWPKAddr(layer, tree, keypair)
	return t.tweak(&adrs, tips[:])
}

// wotsTWPubKey computes the public key of a WOTS-TW keypair.
func (t *hasher) wotsTWPubKey(skSeed *node, layer uint8, tree uint64,
	keypair uint32) node {

	var tips [wotsTWChainsSize]byte
	for i := range uint32(wotsTWChainCount) {
		adrs := wotsTWPRFAddr(layer, tree, keypair, i)
		sk := t.prf(&adrs, skSeed)
		tip := t.wotsTWChain(
			sk, 0, 1<<wotsTWChainBits-1, layer, tree, keypair, i,
		)
		copy(tips[i*n:], tip[:])
	}

	return t.wotsTWCompress(&tips, layer, tree, keypair)
}

// wotsTWSign signs a 16-byte message with a WOTS-TW keypair, appending the
// signature to sig.
func (t *hasher) wotsTWSign(sig []byte, msg, skSeed *node, layer uint8,
	tree uint64, keypair uint32) []byte {

	idx := wotsTWIndexes(msg)
	for i := range uint32(wotsTWChainCount) {
		adrs := wotsTWPRFAddr(layer, tree, keypair, i)
		sk := t.prf(&adrs, skSeed)
		x := t.wotsTWChain(sk, 0, idx[i], layer, tree, keypair, i)
		sig = append(sig, x[:]...)
	}

	return sig
}

// wotsTWPubKeyFromSig recovers a WOTS-TW public key from a signature, which
// must be wotsTWChainsSize bytes.
func (t *hasher) wotsTWPubKeyFromSig(sig []byte, msg *node, layer uint8,
	tree uint64, keypair uint32) node {

	idx := wotsTWIndexes(msg)

	tips := [wotsTWChainsSize]byte(sig)
	adrs := wotsTWHashAddr(layer, tree, keypair, 0, 0)
	t.chains(&adrs, tips[:], idx[:], chainEnds[:])

	return t.wotsTWCompress(&tips, layer, tree, keypair)
}

// wotsCChain iterates a WOTS+C chain from step start to step stop.
func (t *hasher) wotsCChain(x node, start, stop uint32, height uint8,
	index uint64, chain uint32) node {

	adrs := wotsCHashAddr(height, index, chain, 0)

	return t.fChain(&adrs, x, start, stop)
}

// wotsCCompress hashes the chain tips of a WOTS+C key into its public key.
// The hasher's buffer is sized for the larger T_sl input, so T_sf fits.
func (t *hasher) wotsCCompress(tips []byte, height uint8, index uint64) node {
	adrs := wotsCPKAddr(height, index)
	return t.tweak(&adrs, tips)
}

// wotsCMapDigest evaluates a grinding counter and returns the index set it
// yields, and whether that set has the constant sum.
func (t *hasher) wotsCMapDigest(digest *[32]byte, height uint8, index uint64,
	counter uint16) ([wotsCChainCount]uint32, bool) {

	adrs := wotsCGrindAddr(height, index)
	hashed := t.hGrind(&adrs, digest, counter)

	var (
		idx [wotsCChainCount]uint32
		sum uint32
	)
	base2b(hashed[:], wotsCChainBits, idx[:])
	for _, v := range idx {
		sum += v
	}

	return idx, sum == wotsCConstantSum
}

// wotsCGrind finds the smallest counter whose index set has the constant
// sum.
func (t *hasher) wotsCGrind(digest *[32]byte, height uint8,
	index uint64) (uint16, [wotsCChainCount]uint32, error) {

	for counter := range 1 << 16 {
		idx, ok := t.wotsCMapDigest(digest, height, index, uint16(counter))
		if ok {
			return uint16(counter), idx, nil
		}
	}

	return 0, [wotsCChainCount]uint32{}, ErrGrindExhausted
}

// wotsCPubKey computes the public key of the WOTS+C leaf at (height, index)
// of the FXMSS tree whose leaves derive from ls.
func (t *hasher) wotsCPubKey(ls *leafSecret, height uint8,
	index uint64) node {

	var tips [wotsCChainsSize]byte
	for i := range uint32(wotsCChainCount) {
		adrs := wotsCPRFAddr(height, index, ls.structure, i)
		sk := t.prf(&adrs, &ls.seed)
		tip := t.wotsCChain(sk, 0, 1<<wotsCChainBits-1, height, index, i)
		copy(tips[i*n:], tip[:])
	}

	return t.wotsCCompress(tips[:], height, index)
}

// wotsCSign signs a 32-byte digest with the WOTS+C leaf at (height, index),
// appending the two-byte counter and the chain values to sig.
func (t *hasher) wotsCSign(sig []byte, digest *[32]byte, ls *leafSecret,
	height uint8, index uint64) ([]byte, error) {

	counter, idx, err := t.wotsCGrind(digest, height, index)
	if err != nil {
		return nil, err
	}

	sig = append(sig, byte(counter>>8), byte(counter))
	for i := range uint32(wotsCChainCount) {
		adrs := wotsCPRFAddr(height, index, ls.structure, i)
		sk := t.prf(&adrs, &ls.seed)
		x := t.wotsCChain(sk, 0, idx[i], height, index, i)
		sig = append(sig, x[:]...)
	}

	return sig, nil
}

// wotsCPubKeyFromSig recovers a WOTS+C public key from a signature of
// 2 + wotsCChainsSize bytes. It reports false if the counter does not yield
// a constant-sum index set.
func (t *hasher) wotsCPubKeyFromSig(sig []byte, digest *[32]byte,
	height uint8, index uint64) (node, bool) {

	counter := uint16(sig[0])<<8 | uint16(sig[1])
	idx, ok := t.wotsCMapDigest(digest, height, index, counter)
	if !ok {
		return node{}, false
	}

	tips := [wotsCChainsSize]byte(sig[2:])
	adrs := wotsCHashAddr(height, index, 0, 0)
	t.chains(&adrs, tips[:], idx[:], chainEnds[:wotsCChainCount])

	return t.wotsCCompress(tips[:], height, index), true
}
