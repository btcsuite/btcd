// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package filterstore

import (
	"encoding/binary"
	"hash/crc32"

	"github.com/btcsuite/btcd/chainhash/v2"
)

const (
	// recordSize is the size of a serialized record: three hashes, the offset
	// and length of the filter, its checksum, and that of the record.
	recordSize = 3*chainhash.HashSize + 8 + 4 + 4 + 4

	// recordStart is the offset of the first record. The mark has the block of
	// the disk before it for itself.
	recordStart = 4096

	// markSize is the size of the serialized mark: the magic bytes, the length
	// of the data that is durable, and a checksum.
	markSize = 8 + 8 + 4
)

// markMagic has the version of the format in its last byte.
const markMagic = "btcdcf\x00\x01"

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func checksum(b []byte) uint32 { return crc32.Checksum(b, castagnoli) }

// Entry is what the store knows about the filter of a block.
type Entry struct {
	Block, FilterHash, Header chainhash.Hash
}

// record is an Entry with the place of the filter.
type record struct {
	Entry
	off  int64
	size uint32
	sum  uint32
}

func (r *record) end() int64 { return r.off + int64(r.size) }

// put serializes a record into b.
func (r *record) put(b []byte) {
	copy(b, r.Block[:])
	copy(b[32:], r.FilterHash[:])
	copy(b[64:], r.Header[:])
	binary.LittleEndian.PutUint64(b[96:], uint64(r.off))
	binary.LittleEndian.PutUint32(b[104:], r.size)
	binary.LittleEndian.PutUint32(b[108:], r.sum)
	binary.LittleEndian.PutUint32(b[112:], checksum(b[:112]))
}

// parseRecord returns the record in b, and false if there is none.
func parseRecord(b []byte) (record, bool) {
	var r record
	if binary.LittleEndian.Uint32(b[112:]) != checksum(b[:112]) {
		return r, false
	}
	copy(r.Block[:], b)
	copy(r.FilterHash[:], b[32:])
	copy(r.Header[:], b[64:])
	r.off = int64(binary.LittleEndian.Uint64(b[96:]))
	r.size = binary.LittleEndian.Uint32(b[104:])
	r.sum = binary.LittleEndian.Uint32(b[108:])

	return r, r.off >= 0 && r.end() >= r.off
}

// putMark serializes a mark.
func putMark(durable int64) []byte {
	b := append(make([]byte, 0, markSize), markMagic...)
	b = binary.LittleEndian.AppendUint64(b, uint64(durable))

	return binary.LittleEndian.AppendUint32(b, checksum(b))
}

// parseMark returns the mark in b. It is false for one that was never written, or
// not completely. Only a complete one can have another version.
func parseMark(b []byte) (durable int64, ok bool, err error) {
	if binary.LittleEndian.Uint32(b[16:]) != checksum(b[:16]) {
		return 0, false, nil
	}
	if string(b[:8]) != markMagic {
		return 0, false, ErrVersion
	}

	return int64(binary.LittleEndian.Uint64(b[8:])), true, nil
}
