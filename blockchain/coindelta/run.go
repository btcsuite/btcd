// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// A delta holds its entries the way that they are written to a file, also in memory.
// So a merge only looks at the outpoint of an entry and copies the rest, an entry
// takes about half of the memory of a struct, and the garbage collector has nothing
// to look at. An entry is:
//
//	32 bytes  transaction ID
//	uvarint   output index
//	uvarint   number of bytes that follow
//
// and then for a create, which is an output that its delta leaves unspent:
//
//	uvarint   height, times two, plus one if it is from a coinbase
//	uvarint   value
//	          script
//
// or for a spend, which is an input whose output was created before its delta begins:
//
//	uvarint   height
//	uvarint   index of the transaction in the block
//	uvarint   index of the input in the transaction
//
// The hash that entries are sorted by is left out, since it is cheap to compute.

// minEntry is the size of the smallest entry, up to the number of bytes that follow.
const minEntry = chainhash.HashSize + 1 + 1

// section is a list of entries that are sorted by hash and then outpoint, and have an
// outpoint at most once.
type section struct {
	// data has the entries of a section in memory.
	data []byte

	// count is the number of entries.
	count int
}

// run is one shard of a delta.
type run struct{ creates, spends section }

// errEntry is returned for an entry that is not in the format above.
var errEntry = fmt.Errorf("%w: bad entry", ErrCorrupt)

// appendOutpoint appends the start of an entry with size more bytes.
func appendOutpoint(b []byte, op *wire.OutPoint, size int) []byte {
	b = append(b, op.Hash[:]...)
	b = binary.AppendUvarint(b, uint64(op.Index))

	return binary.AppendUvarint(b, uint64(size))
}

// appendCreate appends the entry of an unspent output.
func appendCreate(b []byte, op *wire.OutPoint, c *Coin) []byte {
	var head [2 * binary.MaxVarintLen64]byte
	code := uint64(uint32(c.Height)) << 1
	if c.CoinBase {
		code |= 1
	}
	n := binary.PutUvarint(head[:], code)
	n += binary.PutUvarint(head[n:], uint64(c.Value))
	b = appendOutpoint(b, op, n+len(c.PkScript))
	b = append(b, head[:n]...)

	return append(b, c.PkScript...)
}

// appendSpend appends the entry of a spend.
func appendSpend(b []byte, op *wire.OutPoint, by *Spender) []byte {
	var rest [3 * binary.MaxVarintLen32]byte
	n := binary.PutUvarint(rest[:], uint64(uint32(by.Height)))
	n += binary.PutUvarint(rest[n:], uint64(by.Tx))
	n += binary.PutUvarint(rest[n:], uint64(by.Input))
	b = appendOutpoint(b, op, n)

	return append(b, rest[:n]...)
}

// uvarint32 reads a number of up to 32 bits. The new offset is negative if there is
// none.
func uvarint32(b []byte, at int) (uint32, int) {
	if at < len(b) && b[at] < 0x80 {
		return uint32(b[at]), at + 1
	}
	v, n := binary.Uvarint(b[min(at, len(b)):])
	if n <= 0 || v > 1<<32-1 {
		return 0, -1
	}

	return uint32(v), at + n
}

// decodeCoin reads what follows the outpoint of a create. The script stays where it
// is.
func decodeCoin(rest []byte, coin *Coin) error {
	code, n := uvarint32(rest, 0)
	if n < 0 {
		return errEntry
	}
	value, m := binary.Uvarint(rest[n:])
	if m <= 0 || value > 1<<63-1 {
		return errEntry
	}
	coin.Value = int64(value)
	coin.Height, coin.CoinBase = int32(code>>1), code&1 != 0
	coin.PkScript = rest[n+m : len(rest) : len(rest)]

	return nil
}

// decodeSpender reads what follows the outpoint of a spend.
func decodeSpender(rest []byte, by *Spender) error {
	height, n := uvarint32(rest, 0)
	if n < 0 || height > 1<<31-1 {
		return errEntry
	}
	tx, n := uvarint32(rest, n)
	if n < 0 {
		return errEntry
	}
	input, n := uvarint32(rest, n)
	if n != len(rest) {
		return errEntry
	}
	by.Height, by.Tx, by.Input = int32(height), tx, input

	return nil
}

const (
	// blockSize is the number of bytes from which on a block of a file is
	// complete. Merges read and write one block of each section at a time, so the
	// blocks of a merge should fit into the cache of a core.
	blockSize = 128 << 10

	// blockHeader is the size of what precedes the entries of a block in a file:
	// the number of their bytes, and the checksum.
	blockHeader = 4 + 4
)

// fileSection locates a section in a file. It consists of blocks of whole entries, so
// that each one can be checked before it is used.
type fileSection struct {
	offset, length int64
	count          uint32
}

// reader goes over the entries of a section, in memory or in a file. The fields of the
// current entry only mean something if ok is set.
type reader struct {
	salt Salt

	// ok is false after the last entry, and after an error, which is in err.
	ok  bool
	err error

	// hash and index are those of the current entry. The entry goes from pos to
	// end in buf, and what follows the outpoint starts at rest.
	hash           uint64
	index          uint32
	buf            []byte
	pos, rest, end int

	// left is the number of entries from the current one on.
	left int

	// The blocks that are not in buf yet are in the file f from offset to limit.
	// Before a block takes the place of the last one, release is called, because
	// others may still use a part of that. It may be nil.
	f             *os.File
	offset, limit int64
	release       func() error

	// block is the memory for blocks of files.
	block []byte
}

// openMemory starts to read a section in memory.
func (r *reader) openMemory(salt Salt, s *section) {
	*r = reader{salt: salt, block: r.block, buf: s.data, left: s.count}
	r.load()
}

// openFile starts to read a section in a file.
func (r *reader) openFile(salt Salt, f *os.File, s *fileSection,
	release func() error) {

	*r = reader{
		salt: salt, block: r.block, left: int(s.count), f: f,
		offset: s.offset, limit: s.offset + s.length, release: release,
	}
	r.load()
}

// close drops all references to the section, and keeps the memory for blocks.
func (r *reader) close() { *r = reader{block: r.block} }

// next goes to the next entry.
func (r *reader) next() {
	r.pos = r.end
	r.left--
	r.load()
}

// load reads the outpoint of the entry at pos.
func (r *reader) load() {
	if r.pos == len(r.buf) && r.offset < r.limit {
		if err := r.nextBlock(); err != nil {
			r.fail(err)
			return
		}
	}
	b := r.buf[r.pos:]
	if r.left <= 0 || len(b) < minEntry {
		r.ok = false
		if r.left != 0 || len(b) != 0 {
			r.fail(fmt.Errorf("%w: wrong number of entries",
				ErrCorrupt))
		}
		return
	}
	index, size, n := uint32(b[minEntry-2]), uint32(b[minEntry-1]), minEntry
	if index|size >= 0x80 {
		// One of them has more than one byte.
		index, n = uvarint32(b, chainhash.HashSize)
		if n >= 0 {
			size, n = uvarint32(b, n)
		}
	}
	if n < 0 || uint64(size) > uint64(len(b)-n) {
		r.fail(errEntry)
		return
	}
	r.index, r.rest, r.end = index, r.pos+n, r.pos+n+int(size)
	r.hash = r.salt.key((*chainhash.Hash)(b), index)
	r.ok = true
}

func (r *reader) fail(err error) { r.ok, r.err = false, err }

// nextBlock reads a block of a file.
func (r *reader) nextBlock() error {
	if r.release != nil {
		if err := r.release(); err != nil {
			return err
		}
	}
	var head [blockHeader]byte
	if err := r.read(head[:]); err != nil {
		return err
	}
	size := int64(binary.LittleEndian.Uint32(head[:]))
	if size == 0 || size > r.limit-r.offset {
		return fmt.Errorf("%w: bad block", ErrCorrupt)
	}
	if int64(cap(r.block)) < size {
		// Most blocks are larger than blockSize by a part of an entry.
		r.block = make([]byte, size, max(size, blockSize+1<<10))
	}
	r.buf, r.pos = r.block[:size], 0
	if err := r.read(r.buf); err != nil {
		return err
	}
	if crc32.Checksum(r.buf, castagnoli) !=
		binary.LittleEndian.Uint32(head[4:]) {

		return fmt.Errorf("%w: %s at %d", ErrCorrupt, r.f.Name(),
			r.offset-size)
	}

	return nil
}

func (r *reader) read(b []byte) error {
	if int64(len(b)) > r.limit-r.offset {
		return fmt.Errorf("%w: block ends early", ErrCorrupt)
	}
	_, err := r.f.ReadAt(b, r.offset)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	r.offset += int64(len(b))

	return err
}

// entry returns the bytes of the current entry.
func (r *reader) entry() []byte { return r.buf[r.pos:r.end] }

// outpoint returns the outpoint of the current entry.
func (r *reader) outpoint() wire.OutPoint {
	return wire.OutPoint{
		Hash: chainhash.Hash(r.buf[r.pos:][:chainhash.HashSize]), Index: r.index,
	}
}

// coin reads the coin of the current entry, which is a create. Its script lasts until
// the next block is read.
func (r *reader) coin(coin *Coin) error {
	return decodeCoin(r.buf[r.rest:r.end], coin)
}

// spender reads the input of the current entry, which is a spend.
func (r *reader) spender(by *Spender) error {
	return decodeSpender(r.buf[r.rest:r.end], by)
}

// compare orders the current entries of two readers.
func (r *reader) compare(s *reader) int {
	switch {
	case r.hash < s.hash:
		return -1
	case r.hash > s.hash:
		return 1
	}
	c := bytes.Compare(
		r.buf[r.pos:][:chainhash.HashSize], s.buf[s.pos:][:chainhash.HashSize],
	)

	return cmp.Or(c, cmp.Compare(r.index, s.index))
}

// writer collects the entries of a section, for memory or a file.
type writer struct {
	buf   []byte
	count int

	// If f is set, blocks go there from offset on.
	f              *os.File
	offset, length int64
}

// open starts a section that stays in memory.
func (w *writer) open() { *w = writer{buf: w.buf[:0]} }

// openFile starts a section at an offset of a file.
func (w *writer) openFile(f *os.File, offset int64) {
	*w = writer{buf: append(w.buf[:0], make([]byte, blockHeader)...), f: f,
		offset: offset}
}

// close drops the reference to the file, and keeps the memory.
func (w *writer) close() { *w = writer{buf: w.buf[:0]} }

// add appends an entry.
func (w *writer) add(entry []byte) error {
	w.buf = append(w.buf, entry...)
	w.count++
	if w.f != nil && len(w.buf) >= blockSize {
		return w.flush()
	}

	return nil
}

// flush writes a block.
func (w *writer) flush() error {
	entries := w.buf[blockHeader:]
	if len(entries) == 0 {
		return nil
	}
	binary.LittleEndian.PutUint32(w.buf, uint32(len(entries)))
	binary.LittleEndian.PutUint32(
		w.buf[4:], crc32.Checksum(entries, castagnoli),
	)
	if _, err := w.f.WriteAt(w.buf, w.offset+w.length); err != nil {
		return err
	}
	w.length += int64(len(w.buf))
	w.buf = w.buf[:blockHeader]

	return nil
}

// inMemory returns the section, which gets memory of its own.
func (w *writer) inMemory() section {
	if w.count == 0 {
		return section{}
	}

	return section{data: bytes.Clone(w.buf), count: w.count}
}

// inFile ends a section in a file.
func (w *writer) inFile() (fileSection, error) {
	err := w.flush()

	return fileSection{
		offset: w.offset, length: w.length, count: uint32(w.count),
	}, err
}

// fileRoom returns how much room a section needs in a file at most, if its entries take
// up size bytes.
func fileRoom(size int64) int64 {
	if size == 0 {
		return 0
	}

	return size + (size/(blockSize-blockHeader)+1)*blockHeader
}
