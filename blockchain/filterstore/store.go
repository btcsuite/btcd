// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package filterstore

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/btcsuite/btcd/chainhash/v2"
)

const (
	dataName  = "filters.dat"
	indexName = "index.dat"

	// scanRecords is the number of records that are read at once.
	scanRecords = 4096

	// syncBytes is the number of bytes of filters after which Put makes them
	// durable. Up to about as many are read again after a crash.
	syncBytes = 256 << 20

	// readSize is the most that is read at once for several filters, and
	// readGap the most that is read in vain between two of them.
	readSize, readGap = 1 << 20, 64 << 10
)

var (
	// ErrVersion is returned by Open for files of another version.
	ErrVersion = errors.New("the filter store has an unknown version")

	// ErrCorrupt is returned if something has changed on disk.
	ErrCorrupt = errors.New("the filter store is damaged")

	errClosed = errors.New("the filter store is closed")
)

// file is an open file. The tests have one that forgets what wasn't synced.
type file interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
	Sync() error
	Size() (int64, error)
}

type osFile struct{ *os.File }

func (f osFile) Size() (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}

	return info.Size(), nil
}

// Store keeps the filters of a chain. All methods are safe for concurrent access.
type Store struct {
	data, index file

	// mu is held for reading by everything that uses the files, so that a
	// holder of the lock knows that no write is under way.
	mu sync.RWMutex

	// end is the number of blocks that lookups see, and header the filter
	// header of the last. Only holders of mu for writing change them.
	end    int32
	header chainhash.Hash
	closed bool

	// syncing is held during a Sync.
	syncing sync.Mutex

	// place guards the fields below. It is taken last.
	place sync.Mutex

	// size is the offset for the next filter, and durable the one of the last
	// mark.
	size, durable int64

	// failed is the first error of a write or sync. The system may have dropped
	// the data, and may not report that again, so nothing works after it.
	failed error
}

// Open opens the store in a directory, or makes a new one. Its end is at 0 until
// Settle is called.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	open := func(name string) (file, error) {
		f, err := os.OpenFile(
			filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600,
		)
		if err != nil {
			return nil, err
		}

		return osFile{f}, nil
	}
	data, err := open(dataName)
	if err != nil {
		return nil, err
	}
	index, err := open(indexName)
	if err != nil {
		_ = data.Close()
		return nil, err
	}
	s, err := openFiles(data, index)
	if err == nil {
		err = syncDir(dir)
	}
	if err != nil {
		_, _ = data.Close(), index.Close()
		return nil, err
	}

	return s, nil
}

// syncDir makes the names in a directory durable. Windows can't do that.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	return f.Sync()
}

// openFiles returns the store in two files, after it has cleared the records whose
// filters did not get to the disk.
func openFiles(data, index file) (*Store, error) {
	s := &Store{data: data, index: index}
	size, err := data.Size()
	if err != nil {
		return nil, err
	}
	mark := make([]byte, markSize)
	n, err := index.ReadAt(mark, 0)
	if n == markSize {
		s.durable, _, err = parseMark(mark)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	// Nothing new may be below the mark, not even if the file was cut.
	s.size = max(size, s.durable)

	var (
		buf     []byte
		cleared bool
	)
	err = s.eachRecord(0, func(height int32, b []byte) (bool, error) {
		r, ok := parseRecord(b)
		if !ok || (r.end() <= s.durable && r.end() <= size) {
			return true, nil
		}
		if r.end() <= size {
			if cap(buf) < int(r.size) {
				buf = make([]byte, 2*r.size)
			}
			_, err := data.ReadAt(buf[:r.size], r.off)
			if err != nil && !errors.Is(err, io.EOF) {
				return false, err
			}
			if checksum(buf[:r.size]) == r.sum {
				return true, nil
			}
		}
		cleared = true
		_, err := index.WriteAt(
			make([]byte, recordSize), recordOffset(height),
		)

		return true, err
	})
	if err == nil && cleared {
		// If the data file was cut, new filters make it longer than the
		// mark again, and then a crash must not bring these records back.
		err = index.Sync()
	}
	if err != nil {
		return nil, err
	}

	return s, nil
}

func recordOffset(height int32) int64 {
	return recordStart + int64(height)*recordSize
}

// eachRecord calls f with the bytes of each record from a height on, until f returns
// false or there are no more.
func (s *Store) eachRecord(height int32,
	f func(height int32, b []byte) (bool, error)) error {

	buf := make([]byte, scanRecords*recordSize)
	for {
		n, err := s.index.ReadAt(buf, recordOffset(height))
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		last := errors.Is(err, io.EOF)
		for b := buf[:n]; len(b) >= recordSize; b = b[recordSize:] {
			more, err := f(height, b[:recordSize])
			if err != nil || !more {
				return err
			}
			height++
		}
		if last {
			return nil
		}
	}
}

// record returns the record at a height, and false if there is none.
func (s *Store) record(height int32) (record, bool, error) {
	var b [recordSize]byte
	if height < 0 {
		return record{}, false, nil
	}
	_, err := s.index.ReadAt(b[:], recordOffset(height))
	if errors.Is(err, io.EOF) {
		return record{}, false, nil
	}
	if err != nil {
		return record{}, false, err
	}
	r, ok := parseRecord(b[:])

	return r, ok, nil
}

func wrongFilter(r *record) error {
	return fmt.Errorf("%w: wrong filter for block %v", ErrCorrupt, r.Block)
}

// End returns the number of blocks, from the genesis block on, that lookups see.
func (s *Store) End() int32 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.end
}

// settled returns the record at a height below the end, and false if it is not the one
// of the block. The caller holds mu.
func (s *Store) settled(height int32, block *chainhash.Hash) (record, bool,
	error) {

	if s.closed {
		return record{}, false, errClosed
	}
	if height < 0 || height >= s.end {
		return record{}, false, nil
	}
	r, ok, err := s.record(height)
	if err == nil && !ok {
		err = fmt.Errorf("%w: wrong record at height %d", ErrCorrupt,
			height)
	}

	return r, err == nil && r.Block == *block, err
}

// Entry returns the hash and the header of the filter of a block, or nil if the store
// doesn't have it.
func (s *Store) Entry(height int32, block *chainhash.Hash) (*Entry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok, err := s.settled(height, block)
	if err != nil || !ok {
		return nil, err
	}

	return &r.Entry, nil
}

// Filter returns the serialized filter of a block, or nil if the store doesn't have
// it.
func (s *Store) Filter(height int32, block *chainhash.Hash) ([]byte, error) {
	filters, err := s.Filters([]Block{{height, *block}})
	if err != nil {
		return nil, err
	}

	return filters[0], nil
}

// Block names a block.
type Block struct {
	Height int32
	Hash   chainhash.Hash
}

// Filters returns the serialized filters of many blocks, with nil for those that the
// store doesn't have. Neighboring blocks may have come in another order during a sync.
// So the filters are read in the order of the file, and close ones at once.
func (s *Store) Filters(blocks []Block) ([][]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	type wanted struct {
		record
		pos int
	}
	records := make([]wanted, 0, len(blocks))
	for i := range blocks {
		r, ok, err := s.settled(blocks[i].Height, &blocks[i].Hash)
		if err != nil {
			return nil, err
		}
		if ok {
			records = append(records, wanted{r, i})
		}
	}
	slices.SortFunc(records, func(a, b wanted) int {
		return cmp.Compare(a.off, b.off)
	})

	filters := make([][]byte, len(blocks))
	for len(records) > 0 {
		// The filters of a group are in one piece of the file, which may
		// have a few others in between.
		first, end, n := records[0].off, records[0].end(), 1
		for ; n < len(records); n++ {
			r := &records[n]
			if r.off > end+readGap || r.end() > first+readSize {
				break
			}
			end = max(end, r.end())
		}
		buf := make([]byte, end-first)
		_, err := s.data.ReadAt(buf, first)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		for _, r := range records[:n] {
			b := buf[r.off-first : r.end()-first : r.end()-first]
			if checksum(b) != r.sum {
				return nil, wrongFilter(&r.record)
			}
			if n > 1 {
				// Don't keep the whole piece in memory.
				b = bytes.Clone(b)
			}
			filters[r.pos] = b
		}
		records = records[n:]
	}

	return filters, nil
}

// Has returns whether there is a filter for a block, also if it isn't settled.
func (s *Store) Has(height int32, block *chainhash.Hash) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return false, errClosed
	}
	r, ok, err := s.record(height)

	return ok && r.Block == *block, err
}

// fail keeps the first error of a write, and returns it.
func (s *Store) fail(err error) error {
	s.place.Lock()
	defer s.place.Unlock()
	if s.failed == nil {
		s.failed = err
	}

	return s.failed
}

// write adds a filter to the data file, and then its record. The caller holds mu.
func (s *Store) write(height int32, e Entry, filter []byte) error {
	s.place.Lock()
	err := s.failed
	r := record{
		Entry: e, off: s.size, size: uint32(len(filter)),
		sum: checksum(filter),
	}
	if err == nil {
		s.size += int64(len(filter))
	}
	s.place.Unlock()
	if err != nil {
		return err
	}

	if _, err := s.data.WriteAt(filter, r.off); err != nil {
		return s.fail(err)
	}
	var b [recordSize]byte
	r.put(b[:])
	if _, err := s.index.WriteAt(b[:], recordOffset(height)); err != nil {
		return s.fail(err)
	}

	return nil
}

// Put adds the filter of a block at or after the end, in any order. Any number of
// goroutines may add filters at different heights. The block stays invisible until
// Settle gets to it.
func (s *Store) Put(height int32, block *chainhash.Hash, filter []byte) error {
	s.mu.RLock()
	err := s.checkPut(height)
	if err == nil {
		err = s.write(height, Entry{
			Block: *block, FilterHash: chainhash.DoubleHashH(filter),
		}, filter)
	}
	s.mu.RUnlock()
	if err != nil {
		return err
	}

	s.place.Lock()
	due := s.size-s.durable >= syncBytes
	s.place.Unlock()
	if !due || !s.syncing.TryLock() {
		return nil
	}
	defer s.syncing.Unlock()

	return s.sync()
}

func (s *Store) checkPut(height int32) error {
	switch {
	case s.closed:
		return errClosed
	case height < s.end:
		return fmt.Errorf("the block at height %d is settled", height)
	}

	return nil
}

// Connect adds the filter of the block at the end, and moves the end over it.
func (s *Store) Connect(block *chainhash.Hash, filter []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosed
	}
	e := Entry{Block: *block, FilterHash: chainhash.DoubleHashH(filter)}
	e.Header = nextHeader(&e.FilterHash, &s.header)
	if err := s.write(s.end, e, filter); err != nil {
		return err
	}
	s.end, s.header = s.end+1, e.Header

	return nil
}

// nextHeader is builder.MakeHeaderForFilter for the hash of a filter.
func nextHeader(filterHash, prev *chainhash.Hash) chainhash.Hash {
	var both [2 * chainhash.HashSize]byte
	copy(both[:], filterHash[:])
	copy(both[chainhash.HashSize:], prev[:])

	return chainhash.DoubleHashH(both[:])
}

// Settle moves the end over the filters that are there, up to the first block that
// has none, and returns it. Block returns the hash of the block at a height, or false
// after the tip of the chain. The headers are computed from those before, also for
// records that have one, so a store that was just opened is checked completely.
func (s *Store) Settle(block func(height int32) (chainhash.Hash, bool)) (int32,
	error) {

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errClosed
	}

	// Neighbors that change are written together.
	var (
		changed []byte
		from    int32
	)
	flush := func() error {
		if len(changed) == 0 {
			return nil
		}
		_, err := s.index.WriteAt(changed, recordOffset(from))
		changed = changed[:0]
		if err != nil {
			return s.fail(err)
		}

		return nil
	}
	end, header := s.end, s.header
	err := s.eachRecord(end, func(height int32, b []byte) (bool, error) {
		want, ok := block(height)
		if !ok {
			return false, nil
		}
		r, ok := parseRecord(b)
		if !ok || r.Block != want {
			return false, nil
		}
		header = nextHeader(&r.FilterHash, &header)
		end = height + 1
		if r.Header == header {
			return true, flush()
		}
		r.Header = header
		if len(changed) == 0 {
			from = height
		}
		r.put(b)
		changed = append(changed, b...)
		if len(changed) >= scanRecords*recordSize {
			return true, flush()
		}

		return true, nil
	})
	if err != nil {
		return s.end, err
	}
	if err := flush(); err != nil {
		return s.end, err
	}
	s.end, s.header = end, header

	return end, nil
}

// Truncate moves the end back. Their records stay until others take their place.
func (s *Store) Truncate(end int32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return errClosed
	case end >= s.end:
		return nil
	case end <= 0:
		s.end, s.header = 0, chainhash.Hash{}
		return nil
	}
	r, ok, err := s.record(end - 1)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: wrong record at height %d", ErrCorrupt,
			end-1)
	}
	s.end, s.header = end, r.Header

	return nil
}

// Sync makes all filters durable whose Put or Connect has returned.
func (s *Store) Sync() error {
	s.syncing.Lock()
	defer s.syncing.Unlock()

	return s.sync()
}

// sync does the work of Sync. The caller holds syncing.
func (s *Store) sync() error {
	// Every filter below size has been written when the lock is free, although
	// filters after it may be written while the files are synced.
	s.mu.Lock()
	s.place.Lock()
	size, done, err := s.size, s.size == s.durable, s.failed
	s.place.Unlock()
	if s.closed {
		err = errClosed
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}

	// Without new filters, there can still be new headers in the records.
	if err := s.data.Sync(); err != nil {
		return s.fail(err)
	}
	if err := s.index.Sync(); err != nil {
		return s.fail(err)
	}
	if done {
		return nil
	}

	// The mark may get to the disk at any time from now on.
	if _, err := s.index.WriteAt(putMark(size), 0); err != nil {
		return s.fail(err)
	}
	s.place.Lock()
	s.durable = size
	s.place.Unlock()

	return nil
}

// Size returns the length of the data file.
func (s *Store) Size() int64 {
	s.place.Lock()
	defer s.place.Unlock()

	return s.size
}

// Close makes everything durable and closes the files. It may be called again.
func (s *Store) Close() error {
	s.syncing.Lock()
	defer s.syncing.Unlock()
	err := s.sync()
	if errors.Is(err, errClosed) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true

	return errors.Join(err, s.data.Close(), s.index.Close())
}

// Remove deletes the store in a directory, which must not be open. Files that aren't
// part of it stay.
func Remove(dir string) error {
	for _, name := range []string{indexName, dataName} {
		err := os.Remove(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	err := os.Remove(dir)
	if os.IsNotExist(err) {
		return nil
	}

	return err
}
