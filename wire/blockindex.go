// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wire

import (
	"crypto/sha256"
	"encoding/binary"
	"io"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
)

// ParsedBlock is a block whose scripts, witnesses and transactions are parts of the
// bytes that it was parsed from. Nothing may change these bytes, or use them for
// something else, as long as any part of the block is in use.
type ParsedBlock struct {
	MsgBlock

	// Raw is what the block was parsed from.
	Raw []byte

	// Locs says where in Raw the transactions are.
	Locs []TxLoc

	// TxIDs and WitnessIDs are the hashes of the transactions without and
	// with their witnesses. They are empty before Hash.
	TxIDs, WitnessIDs []chainhash.Hash

	// bases holds, for each transaction, the end of its outputs, counted
	// from its start. It is zero if the transaction has no witness.
	bases []uint32
}

// blockCursor walks over the bytes of a block. After a read beyond the end, ok is
// false for good, and all reads return zeros.
type blockCursor struct {
	raw []byte
	pos int
	ok  bool

	// err is a mistake other than a missing end.
	err error
}

func (c *blockCursor) skip(n uint64) int {
	start := c.pos
	if !c.ok || n > uint64(len(c.raw)-c.pos) {
		c.ok = false
		return 0
	}
	c.pos += int(n)

	return start
}

func (c *blockCursor) uint32() uint32 {
	at := c.skip(4)
	if !c.ok {
		return 0
	}

	return binary.LittleEndian.Uint32(c.raw[at:])
}

// varInt reads a number, which must have its shortest form.
func (c *blockCursor) varInt() uint64 {
	at := c.skip(1)
	if !c.ok {
		return 0
	}
	first := c.raw[at]
	if first < 0xfd {
		return uint64(first)
	}
	var value, least uint64
	size := uint64(2) << (first - 0xfd)
	at = c.skip(size)
	if !c.ok {
		return 0
	}
	switch first {
	case 0xfd:
		value = uint64(binary.LittleEndian.Uint16(c.raw[at:]))
		least = 0xfd
	case 0xfe:
		value = uint64(binary.LittleEndian.Uint32(c.raw[at:]))
		least = 0x10000
	default:
		value = binary.LittleEndian.Uint64(c.raw[at:])
		least = 0x100000000
	}
	if value < least {
		c.ok = false
		c.err = messageError("ParseBlock", "number isn't in its "+
			"shortest form")

		return 0
	}

	return value
}

// count reads the number of elements that follow, each of which takes at least the
// given number of bytes.
func (c *blockCursor) count(least int) int {
	n := c.varInt()
	if !c.ok || n > uint64((len(c.raw)-c.pos)/least) {
		c.ok = false
		return 0
	}

	return int(n)
}

// bytes reads a length and as many bytes. The capacity of the result ends with it, so
// that an append can't change what follows.
func (c *blockCursor) bytes() []byte {
	n := c.varInt()
	at := c.skip(n)
	if !c.ok {
		return nil
	}

	return c.raw[at:c.pos:c.pos]
}

func (c *blockCursor) fail() error {
	if c.err != nil {
		return c.err
	}

	return io.ErrUnexpectedEOF
}

// blockCounts is the number of elements in a whole block.
type blockCounts struct{ ins, outs, items int }

// scanTx walks over a transaction, adds up its elements, and returns the end of its
// outputs if it has a witness.
func (c *blockCursor) scanTx(total *blockCounts) uint32 {
	start := c.pos
	c.skip(4)
	witness := c.ok && c.pos < len(c.raw) && c.raw[c.pos] == TxFlagMarker
	if witness {
		at := c.skip(2)
		if c.ok && TxFlag(c.raw[at+1]) != WitnessFlag {
			c.ok = false
			c.err = messageError("ParseBlock", "unknown flag of a "+
				"transaction")
		}
	}
	ins := c.count(minTxInPayload)
	for i := 0; i < ins && c.ok; i++ {
		c.skip(36)
		c.skip(c.varInt())
		c.skip(4)
	}
	outs := c.count(MinTxOutPayload)
	for i := 0; i < outs && c.ok; i++ {
		c.skip(8)
		c.skip(c.varInt())
	}
	total.ins += ins
	total.outs += outs
	if !witness {
		c.skip(4)
		return 0
	}
	base := c.pos - start
	any := false
	for i := 0; i < ins && c.ok; i++ {
		items := c.count(1)
		for j := 0; j < items && c.ok; j++ {
			c.skip(c.varInt())
		}
		total.items += items
		any = any || items > 0
	}
	if c.ok && !any {
		c.ok = false
		c.err = errSuperfluousWitnessRecord
	}
	c.skip(4)

	return uint32(base)
}

// ParseBlock parses a block that takes up all of raw, without copying from it. It
// accepts the same bytes as MsgBlock.Deserialize, except that nothing may follow the
// block, and the resulting MsgBlock is the same.
//
// The first of two passes over the bytes checks them and counts the elements. The
// second one can then put all elements of a kind into a single array. The number of
// allocations is the same for every block.
func ParseBlock(raw []byte) (*ParsedBlock, error) {
	if len(raw) > MaxBlockPayload {
		return nil, messageError("ParseBlock", "block is too large")
	}
	c := blockCursor{raw: raw, ok: true}
	c.skip(blockHeaderLen)
	numTxs := c.count(minTxPayload)
	if !c.ok {
		return nil, c.fail()
	}
	b := &ParsedBlock{
		Raw:   raw,
		Locs:  make([]TxLoc, numTxs),
		bases: make([]uint32, numTxs),
	}
	first := c.pos
	var total blockCounts
	for i := range b.Locs {
		start := c.pos
		b.bases[i] = c.scanTx(&total)
		if !c.ok {
			return nil, c.fail()
		}
		b.Locs[i] = TxLoc{TxStart: start, TxLen: c.pos - start}
	}
	if c.pos != len(raw) {
		return nil, messageError("ParseBlock", "bytes after the block")
	}

	b.fill(blockCursor{raw: raw, pos: first, ok: true}, total)

	return b, nil
}

// fill sets the MsgBlock from bytes that have been scanned.
func (b *ParsedBlock) fill(c blockCursor, total blockCounts) {
	header := b.Raw[:blockHeaderLen]
	b.Header.Version = int32(binary.LittleEndian.Uint32(header))
	copy(b.Header.PrevBlock[:], header[4:])
	copy(b.Header.MerkleRoot[:], header[36:])
	seconds := binary.LittleEndian.Uint32(header[68:])
	b.Header.Timestamp = time.Unix(int64(seconds), 0)
	b.Header.Bits = binary.LittleEndian.Uint32(header[72:])
	b.Header.Nonce = binary.LittleEndian.Uint32(header[76:])

	var (
		txs     = make([]MsgTx, len(b.Locs))
		ins     = make([]TxIn, total.ins)
		inPtrs  = make([]*TxIn, total.ins)
		outs    = make([]TxOut, total.outs)
		outPtrs = make([]*TxOut, total.outs)
		items   = make([][]byte, total.items)
	)
	b.Transactions = make([]*MsgTx, len(txs))
	for i := range txs {
		tx := &txs[i]
		b.Transactions[i] = tx
		tx.Version = int32(c.uint32())
		if b.bases[i] != 0 {
			c.skip(2)
		}

		n := c.count(minTxInPayload)
		txIns := ins[:n:n]
		tx.TxIn, ins, inPtrs = inPtrs[:n:n], ins[n:], inPtrs[n:]
		for j := range txIns {
			in := &txIns[j]
			tx.TxIn[j] = in
			at := c.skip(36)
			copy(in.PreviousOutPoint.Hash[:], c.raw[at:])
			in.PreviousOutPoint.Index = binary.LittleEndian.Uint32(
				c.raw[at+32:],
			)
			in.SignatureScript = c.bytes()
			in.Sequence = c.uint32()
		}

		n = c.count(MinTxOutPayload)
		txOuts := outs[:n:n]
		tx.TxOut, outs, outPtrs = outPtrs[:n:n], outs[n:], outPtrs[n:]
		for j := range txOuts {
			out := &txOuts[j]
			tx.TxOut[j] = out
			at := c.skip(8)
			out.Value = int64(binary.LittleEndian.Uint64(c.raw[at:]))
			out.PkScript = c.bytes()
		}

		if b.bases[i] != 0 {
			for j := range txIns {
				n := c.count(1)
				txIns[j].Witness = items[:n:n]
				items = items[n:]
				for k := range txIns[j].Witness {
					txIns[j].Witness[k] = c.bytes()
				}
			}
		}
		tx.LockTime = c.uint32()
	}
}

// Hash computes the hashes of all transactions.
func (b *ParsedBlock) Hash() {
	hashes := make([]chainhash.Hash, 2*len(b.Locs))
	b.TxIDs = hashes[:len(b.Locs):len(b.Locs)]
	b.WitnessIDs = hashes[len(b.Locs):]
	h := sha256.New()
	var sum [sha256.Size]byte
	for i, loc := range b.Locs {
		raw := b.Raw[loc.TxStart : loc.TxStart+loc.TxLen]
		b.WitnessIDs[i] = chainhash.DoubleHashH(raw)
		if b.bases[i] == 0 {
			b.TxIDs[i] = b.WitnessIDs[i]
			continue
		}

		// The marker, the flag and the witnesses are left out.
		h.Reset()
		h.Write(raw[:4])
		h.Write(raw[6:b.bases[i]])
		h.Write(raw[len(raw)-4:])
		h.Sum(sum[:0])
		b.TxIDs[i] = sha256.Sum256(sum[:])
	}
}
