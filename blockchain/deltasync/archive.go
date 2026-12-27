// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// recordMagic starts every record of an archive.
	recordMagic = 0x6b6c6264

	// recordHeader is the size of the magic, the height, the length and the
	// checksum that precede a block.
	recordHeader = 4 + 4 + 4 + 4

	// maxRecord is larger than any valid block.
	maxRecord = 4_000_000
)

// segmentSize is the size at which an archive starts a new file.
const segmentSize = 512 << 20

// ErrCorrupt is returned for a block, or another part of a file, that isn't what
// was written.
var ErrCorrupt = errors.New("corrupt file")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// location is the place of a block in an archive.
type location struct {
	segment uint32
	size    uint32
	offset  int64
	hash    chainhash.Hash
}

// Archive stores blocks in the order in which they arrive. It is append-only,
// and every record says which height it is for, so the index is rebuilt from the
// files. Blocks of the archive are not trusted: whoever reads them after a
// restart must check them like blocks from a peer.
type Archive struct {
	dir string

	mu       sync.RWMutex
	segments []*os.File
	end      int64
	index    map[int32]location
	bytes    int64

	// writing is held for reading while a record is written, and hole is the
	// error that has left a part of a file without one.
	writing sync.RWMutex
	hole    error
}

// OpenArchive opens the archive in a directory, which is created if needed. A
// record that wasn't written completely is dropped, together with everything
// after it in the same file.
func OpenArchive(dir string) (*Archive, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	a := &Archive{dir: dir, index: make(map[int32]location)}
	for {
		f, err := os.OpenFile(a.path(len(a.segments)), os.O_RDWR, 0)
		if errors.Is(err, os.ErrNotExist) {
			return a, nil
		}
		if err == nil {
			a.segments = append(a.segments, f)
			err = a.scan(f)
		}
		if err != nil {
			return nil, errors.Join(err, a.Close())
		}
	}
}

// scan indexes the records of the last segment.
func (a *Archive) scan(f *os.File) error {
	var (
		header [recordHeader]byte
		buf    []byte
		r      = bufio.NewReaderSize(f, 1<<20)
	)
	a.end = 0
	for {
		_, err := io.ReadFull(r, header[:])
		if err == io.EOF {
			return nil
		}
		size := binary.LittleEndian.Uint32(header[8:])
		if err == nil && (size > maxRecord ||
			binary.LittleEndian.Uint32(header[:]) != recordMagic) {

			err = ErrCorrupt
		}
		if err == nil {
			buf = append(buf[:0], make([]byte, size)...)
			_, err = io.ReadFull(r, buf)
		}
		if err == nil && checksum(header[:], buf) !=
			binary.LittleEndian.Uint32(header[12:]) {

			err = ErrCorrupt
		}
		switch {
		case err == nil:

		case errors.Is(err, io.EOF), errors.Is(err, ErrCorrupt),
			errors.Is(err, io.ErrUnexpectedEOF):

			return f.Truncate(a.end)

		default:
			return err
		}

		height := int32(binary.LittleEndian.Uint32(header[4:]))
		a.index[height] = location{
			uint32(len(a.segments) - 1), size, a.end + recordHeader,
			blockHash(buf),
		}
		a.end += recordHeader + int64(size)
		a.bytes += int64(size)
	}
}

func checksum(header, block []byte) uint32 {
	return crc32.Update(
		crc32.Checksum(header[4:12], castagnoli), castagnoli, block,
	)
}

// blockHash returns the hash of a serialized block.
func blockHash(block []byte) chainhash.Hash {
	return chainhash.DoubleHashH(
		block[:min(len(block), wire.MaxBlockHeaderPayload)],
	)
}

func (a *Archive) path(segment int) string {
	return filepath.Join(a.dir, fmt.Sprintf("%05d.blocks", segment))
}

// Put stores the serialized block for a height, and replaces an earlier one.
// It is safe for concurrent use.
func (a *Archive) Put(height int32, block []byte) error {
	header := make([]byte, recordHeader)
	binary.LittleEndian.PutUint32(header, recordMagic)
	binary.LittleEndian.PutUint32(header[4:], uint32(height))
	binary.LittleEndian.PutUint32(header[8:], uint32(len(block)))
	binary.LittleEndian.PutUint32(header[12:], checksum(header, block))

	a.writing.RLock()
	defer a.writing.RUnlock()

	// Only the allocation of space is serial.
	a.mu.Lock()
	if len(a.segments) == 0 || a.end >= segmentSize {
		f, err := os.OpenFile(
			a.path(len(a.segments)),
			os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600,
		)
		if err != nil {
			a.mu.Unlock()
			return err
		}
		a.segments = append(a.segments, f)
		a.end = 0
	}
	f, offset := a.segments[len(a.segments)-1], a.end
	loc := location{
		uint32(len(a.segments) - 1), uint32(len(block)),
		offset + recordHeader, blockHash(block),
	}
	a.end += recordHeader + int64(len(block))
	a.mu.Unlock()

	// A record is complete only with both parts, whatever is written first:
	// the header has a checksum of all.
	_, err := f.WriteAt(header, offset)
	if err == nil {
		_, err = f.WriteAt(block, loc.offset)
	}
	if err != nil {
		a.mu.Lock()
		a.hole = err
		a.mu.Unlock()

		return err
	}

	a.mu.Lock()
	a.index[height] = loc
	a.bytes += int64(len(block))
	a.mu.Unlock()

	return nil
}

// Get returns the block for a height.
func (a *Archive) Get(height int32) ([]byte, error) {
	a.mu.RLock()
	loc, ok := a.index[height]
	var f *os.File
	if ok {
		f = a.segments[loc.segment]
	}
	a.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("no block for height %d in the archive",
			height)
	}

	buf := make([]byte, recordHeader+int(loc.size))
	_, err := f.ReadAt(buf, loc.offset-recordHeader)
	if err != nil {
		return nil, err
	}
	header, block := buf[:recordHeader], buf[recordHeader:]
	if int32(binary.LittleEndian.Uint32(header[4:])) != height ||
		binary.LittleEndian.Uint32(header[12:]) !=
			checksum(header, block) {

		return nil, fmt.Errorf("block at height %d: %w", height,
			ErrCorrupt)
	}

	return block, nil
}

// Has returns whether the block for a height is there and has the given hash.
func (a *Archive) Has(height int32, hash *chainhash.Hash) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()

	loc, ok := a.index[height]
	return ok && loc.hash == *hash
}

// Len returns the number of heights that there is a block for.
func (a *Archive) Len() int {
	a.mu.RLock()
	defer a.mu.RUnlock()

	return len(a.index)
}

// Bytes returns the size of all blocks that were stored.
func (a *Archive) Bytes() int64 {
	a.mu.RLock()
	defer a.mu.RUnlock()

	return a.bytes
}

// Sync makes all blocks durable whose Put has returned.
func (a *Archive) Sync() error {
	// OpenArchive drops everything after a record that wasn't written. So
	// wait for the writes that are under way: they may be to an earlier part
	// of the file than ones that are done. Later ones go to the end.
	a.writing.Lock()
	a.mu.RLock()
	segments, hole := a.segments, a.hole
	a.mu.RUnlock()
	a.writing.Unlock()
	if hole != nil {
		return fmt.Errorf("the archive is incomplete: %w", hole)
	}
	for _, f := range segments {
		if err := f.Sync(); err != nil {
			return err
		}
	}

	return syncDir(a.dir)
}

// Close closes the files.
func (a *Archive) Close() error {
	var errs []error
	for _, f := range a.segments {
		errs = append(errs, f.Close())
	}

	return errors.Join(errs...)
}
