// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package filterstore

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2/gcs/builder"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
)

var errCrashed = errors.New("crashed")

// disk counts the changes of its files. The one with the number crashAt and all
// later ones fail.
type disk struct {
	mu             sync.Mutex
	steps, crashAt int
}

func (d *disk) step() error {
	d.steps++
	if d.steps > d.crashAt {
		return errCrashed
	}

	return nil
}

// memFile is a file in memory. After a crash, each of its sectors has either what
// was synced or what was written last.
type memFile struct {
	disk          *disk
	data, durable []byte
}

func (f *memFile) ReadAt(b []byte, off int64) (int, error) {
	f.disk.mu.Lock()
	defer f.disk.mu.Unlock()
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(b, f.data[off:])
	if n < len(b) {
		return n, io.EOF
	}

	return n, nil
}

func (f *memFile) WriteAt(b []byte, off int64) (int, error) {
	f.disk.mu.Lock()
	defer f.disk.mu.Unlock()
	if err := f.disk.step(); err != nil {
		return 0, err
	}
	if end := int(off) + len(b); end > len(f.data) {
		f.data = append(f.data, make([]byte, end-len(f.data))...)
	}

	return copy(f.data[off:], b), nil
}

func (f *memFile) Sync() error {
	f.disk.mu.Lock()
	defer f.disk.mu.Unlock()
	if err := f.disk.step(); err != nil {
		return err
	}
	f.durable = bytes.Clone(f.data)

	return nil
}

func (f *memFile) Size() (int64, error) { return int64(len(f.data)), nil }

func (f *memFile) Close() error { return nil }

// crash returns what a restart might find.
func (f *memFile) crash(rng *rand.Rand, d *disk) *memFile {
	const sector = 512
	size := len(f.durable) + rng.IntN(len(f.data)-len(f.durable)+1)
	if rng.IntN(2) == 0 {
		size = len(f.data)
	}
	after := make([]byte, size)
	copy(after, f.durable)
	often := 1 + rng.IntN(8)
	for i := 0; i < size; i += sector {
		if rng.IntN(often) == 0 {
			copy(after[i:min(i+sector, size)], f.data[i:])
		}
	}

	return &memFile{disk: d, data: after, durable: bytes.Clone(after)}
}

// block is a block of a made-up chain.
type block struct {
	hash   chainhash.Hash
	filter []byte
}

func randomBlock(rng *rand.Rand) block {
	var b block
	for i := range b.hash {
		b.hash[i] = byte(rng.Uint32())
	}
	b.filter = make([]byte, 1+rng.IntN(1500))
	for i := range b.filter {
		b.filter[i] = byte(rng.Uint32())
	}

	return b
}

func lookup(chain []block) func(int32) (chainhash.Hash, bool) {
	return func(height int32) (chainhash.Hash, bool) {
		if int(height) >= len(chain) {
			return chainhash.Hash{}, false
		}

		return chain[height].hash, true
	}
}

// requireChain checks that the store has the first blocks of a chain and no others.
func requireChain(t *testing.T, s *Store, chain []block) {
	t.Helper()
	require.EqualValues(t, len(chain), s.End())
	var header chainhash.Hash
	for i := range chain {
		filter, err := s.Filter(int32(i), &chain[i].hash)
		require.NoError(t, err)
		require.True(t, bytes.Equal(chain[i].filter, filter))

		header = chainhash.DoubleHashH(append(
			chainhash.DoubleHashB(filter), header[:]...,
		))
		e, err := s.Entry(int32(i), &chain[i].hash)
		require.NoError(t, err)
		require.Equal(t, &Entry{
			Block: chain[i].hash, Header: header,
			FilterHash: chainhash.DoubleHashH(filter),
		}, e)
	}

	// All at once, with some that the store doesn't have.
	ask := []Block{{Height: -1}, {Height: int32(len(chain))}}
	for i := range chain {
		ask = append(ask, Block{int32(i), chain[i].hash}, Block{
			Height: int32(i),
		})
	}
	filters, err := s.Filters(ask)
	require.NoError(t, err)
	require.Len(t, filters, len(ask))
	require.Nil(t, filters[0])
	require.Nil(t, filters[1])
	for i := range chain {
		require.True(t, bytes.Equal(chain[i].filter, filters[2+2*i]))
		require.Nil(t, filters[3+2*i])
	}
	filter, err := s.Filter(int32(len(chain)), &chainhash.Hash{})
	require.NoError(t, err)
	require.Nil(t, filter)
	if len(chain) > 0 {
		e, err := s.Entry(0, &chainhash.Hash{1})
		require.NoError(t, err)
		require.Nil(t, e)
	}
}

// fill adds the filters that a chain lacks, in any order.
func fill(s *Store, rng *rand.Rand, chain []block) error {
	end := int(s.End())
	for _, i := range rng.Perm(len(chain) - end) {
		h := int32(end + i)
		b := &chain[h]
		if has, err := s.Has(h, &b.hash); err != nil {
			return err
		} else if has {
			continue
		}
		if err := s.Put(h, &b.hash, b.filter); err != nil {
			return err
		}
	}

	return nil
}

// TestCrashes does random things with a store, with a crash after a random number of
// writes. A store that is opened again may lack filters, but must never have a wrong
// one, and must still have all that were there at the last Sync.
func TestCrashes(t *testing.T) {
	t.Parallel()

	lost, kept := 0, 0
	for seed := range uint64(500) {
		rng := rand.New(rand.NewPCG(seed, 1))
		d := &disk{crashAt: 1 + rng.IntN(150)}
		data, index := &memFile{disk: d}, &memFile{disk: d}
		var (
			chain []block

			// synced has the blocks that a Sync has made durable,
			// as long as nothing took their place.
			synced = map[int32]block{}
		)
		for restarts := range 5 {
			s, err := openFiles(data, index)
			ops := func() error {
				if err != nil {
					return err
				}
				end, err := s.Settle(lookup(chain))
				if err != nil {
					return err
				}
				requireChain(t, s, chain[:end])
				for h, b := range synced {
					has, err := s.Has(h, &b.hash)
					require.NoError(t, err)
					require.True(t, has)
				}
				kept += int(end)
				lost += len(chain) - int(end)
				if err := fill(s, rng, chain); err != nil {
					return err
				}
				_, err = s.Settle(lookup(chain))
				if err != nil {
					return err
				}
				requireChain(t, s, chain)

				for range 30 {
					switch rng.IntN(8) {
					case 0:
						if err := s.Sync(); err != nil {
							return err
						}
						clear(synced)
						for i := range chain {
							synced[int32(i)] = chain[i]
						}

					case 1:
						// A reorganization.
						n := len(chain) - min(len(chain),
							rng.IntN(4))
						if err := s.Truncate(int32(n)); err != nil {
							return err
						}
						chain = chain[:n:n]

					case 2:
						// Many blocks at once.
						for i := range 5 {
							h := int32(len(chain) + i)
							delete(synced, h)
						}
						for range 5 {
							chain = append(chain,
								randomBlock(rng))
						}
						if err := fill(s, rng, chain); err != nil {
							return err
						}
						_, err := s.Settle(lookup(chain))
						if err != nil {
							return err
						}

					default:
						b := randomBlock(rng)
						delete(synced, int32(len(chain)))
						err := s.Connect(&b.hash, b.filter)
						if err != nil {
							return err
						}
						chain = append(chain, b)
					}
				}
				requireChain(t, s, chain)

				return nil
			}()
			if ops != nil {
				require.ErrorIs(t, ops, errCrashed)
			}
			if ops != nil && s != nil && err == nil {
				// Nothing works after an error.
				require.Error(t, s.Connect(&chainhash.Hash{}, nil))
			}
			d = &disk{crashAt: 1 + rng.IntN(150)}
			if restarts == 3 {
				d.crashAt = 1 << 30
			}
			data, index = data.crash(rng, d), index.crash(rng, d)
		}
	}
	require.Greater(t, lost, 300)
	require.Greater(t, kept, 1000)
}

// TestFiles uses real files with many goroutines, and damages them.
func TestFiles(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(1, 2))
	chain := make([]block, 9000)
	for i := range chain {
		chain[i] = randomBlock(rng)
	}
	dir := filepath.Join(t.TempDir(), "filters")
	s, err := Open(dir)
	require.NoError(t, err)

	// The blocks come in any order, while others read and sync.
	var (
		wg   sync.WaitGroup
		jobs = make(chan int32)
	)
	for range 8 {
		wg.Go(func() {
			for h := range jobs {
				b := &chain[h]
				if s.Put(h, &b.hash, b.filter) != nil {
					t.Error("Put failed")
				}
				if h%1000 == 0 && s.Sync() != nil {
					t.Error("Sync failed")
				}
			}
		})
	}
	for _, h := range rng.Perm(len(chain)) {
		if h != 5000 {
			jobs <- int32(h)
		}
	}
	close(jobs)
	wg.Wait()
	end, err := s.Settle(lookup(chain))
	require.NoError(t, err)
	require.EqualValues(t, 5000, end)
	require.Error(t, s.Put(4999, &chain[4999].hash, nil))
	require.NoError(t, s.Put(5000, &chain[5000].hash, chain[5000].filter))
	_, err = s.Settle(lookup(chain))
	require.NoError(t, err)
	requireChain(t, s, chain)
	require.NoError(t, s.Close())
	require.NoError(t, s.Close())
	_, err = s.Filter(0, &chain[0].hash)
	require.ErrorIs(t, err, errClosed)

	reopen := func() {
		s, err = Open(dir)
		require.NoError(t, err)
		end, err = s.Settle(lookup(chain))
		require.NoError(t, err)
	}
	reopen()
	requireChain(t, s, chain)

	// The headers are those of BIP 157.
	e, err := s.Entry(1, &chain[1].hash)
	require.NoError(t, err)
	first, err := s.Entry(0, &chain[0].hash)
	require.NoError(t, err)
	require.Equal(t, nextHeader(&e.FilterHash, &first.Header), e.Header)
	require.NoError(t, s.Close())

	damage := func(name string, off int64) {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR, 0)
		require.NoError(t, err)
		var b [1]byte
		_, err = f.ReadAt(b[:], off)
		require.NoError(t, err)
		b[0] ^= 1
		_, err = f.WriteAt(b[:], off)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	// A changed filter is noticed when it is read.
	r, ok, err := func() (record, bool, error) {
		reopen()
		defer func() { require.NoError(t, s.Close()) }()

		return s.record(77)
	}()
	require.NoError(t, err)
	require.True(t, ok)
	damage(dataName, r.off)
	reopen()
	require.EqualValues(t, len(chain), end)
	_, err = s.Filter(77, &chain[77].hash)
	require.ErrorIs(t, err, ErrCorrupt)
	_, err = s.Filter(78, &chain[78].hash)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// Without the mark, all filters are read at the start.
	damage(indexName, 0)
	reopen()
	require.EqualValues(t, 77, end)
	require.NoError(t, s.Put(77, &chain[77].hash, chain[77].filter))
	_, err = s.Settle(lookup(chain))
	require.NoError(t, err)
	requireChain(t, s, chain)
	require.NoError(t, s.Close())

	// A changed record is as good as none.
	damage(indexName, recordOffset(42)+70)
	reopen()
	require.EqualValues(t, 42, end)
	require.NoError(t, s.Close())

	// So are all records if the filters are gone, and new filters don't end up
	// where the old ones were.
	require.NoError(t, os.Truncate(filepath.Join(dir, dataName), 0))
	reopen()
	require.Zero(t, end)
	require.GreaterOrEqual(t, s.Size(), r.end())
	require.NoError(t, s.Close())

	// Another version is left alone.
	mark := putMark(5)
	mark[7]++
	f, err := os.OpenFile(filepath.Join(dir, indexName), os.O_RDWR, 0)
	require.NoError(t, err)
	copy(mark[16:], []byte{0, 0, 0, 0})
	sum := checksum(mark[:16])
	mark[16], mark[17] = byte(sum), byte(sum>>8)
	mark[18], mark[19] = byte(sum>>16), byte(sum>>24)
	_, err = f.WriteAt(mark, 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = Open(dir)
	require.ErrorIs(t, err, ErrVersion)

	require.NoError(t, Remove(dir))
	require.NoFileExists(t, dir)
	require.NoError(t, Remove(dir))
}

// TestHeader compares a header with the one of the builder.
func TestHeader(t *testing.T) {
	t.Parallel()

	f, err := builder.BuildBasicFilterFromScripts(
		&chainhash.Hash{1}, [][]byte{{1}, {2}}, [][]byte{{3}},
	)
	require.NoError(t, err)
	want, err := builder.MakeHeaderForFilter(f, chainhash.Hash{7})
	require.NoError(t, err)
	hash, err := builder.GetFilterHash(f)
	require.NoError(t, err)
	require.Equal(t, want, nextHeader(&hash, &chainhash.Hash{7}))
}

// TestFailedSync checks that a store doesn't go on after an error, since the system
// may report the next sync as a success although writes are lost.
func TestFailedSync(t *testing.T) {
	t.Parallel()

	d := &disk{crashAt: 1 << 30}
	s, err := openFiles(&memFile{disk: d}, &memFile{disk: d})
	require.NoError(t, err)
	require.NoError(t, s.Connect(&chainhash.Hash{1}, []byte{1}))
	d.crashAt = d.steps
	require.ErrorIs(t, s.Sync(), errCrashed)
	d.crashAt = 1 << 30
	require.ErrorIs(t, s.Sync(), errCrashed)
	require.ErrorIs(t, s.Connect(&chainhash.Hash{2}, []byte{2}), errCrashed)
	require.ErrorIs(t, s.Put(5, &chainhash.Hash{2}, []byte{2}), errCrashed)
	require.ErrorIs(t, s.Close(), errCrashed)
}

// TestCutThenCrash deletes the filters, and loses all writes to the index after that.
// The old records must not come back when new filters are where the old ones were.
func TestCutThenCrash(t *testing.T) {
	t.Parallel()

	d := &disk{crashAt: 1 << 30}
	data, index := &memFile{disk: d}, &memFile{disk: d}
	s, err := openFiles(data, index)
	require.NoError(t, err)
	chain := []block{{chainhash.Hash{1}, []byte{1}}}
	require.NoError(t, s.Connect(&chain[0].hash, chain[0].filter))
	require.NoError(t, s.Close())
	index.durable = bytes.Clone(index.data)

	data.data = nil
	s, err = openFiles(data, index)
	require.NoError(t, err)
	require.NoError(t, s.Connect(&chainhash.Hash{2}, []byte{2, 2}))

	index.data = bytes.Clone(index.durable)
	s, err = openFiles(data, index)
	require.NoError(t, err)
	end, err := s.Settle(lookup(chain))
	require.NoError(t, err)
	require.Zero(t, end)
}

// TestCheck checks that Check finds everything that is wrong, and changes nothing.
func TestCheck(t *testing.T) {
	rng := rand.New(rand.NewPCG(21, 22))
	chain := make([]block, 50)
	hashes := make([]chainhash.Hash, len(chain))
	d := &disk{crashAt: 1 << 30}
	data, index := &memFile{disk: d}, &memFile{disk: d}
	s, err := openFiles(data, index)
	require.NoError(t, err)
	for i := range chain {
		chain[i] = randomBlock(rng)
		hashes[i] = chain[i].hash
		require.NoError(t, s.Connect(&chain[i].hash, chain[i].filter))
	}
	require.NoError(t, s.Check(hashes, 3))
	require.NoError(t, s.Check(hashes[:20], 3))
	require.ErrorContains(t, s.Check(append(hashes, hashes[0]), 3),
		"at height 50")

	other := slices.Clone(hashes)
	other[30][0]++
	require.ErrorContains(t, s.Check(other, 3), "at height 30")

	// A record with the right checksum and a wrong hash.
	change := func(f func(r *record)) (undo func()) {
		at := index.data[recordOffset(40):][:recordSize]
		before := bytes.Clone(at)
		r, ok := parseRecord(at)
		require.True(t, ok)
		f(&r)
		r.put(at)

		return func() { copy(at, before) }
	}
	undo := change(func(r *record) { r.Header[5]++ })
	require.ErrorContains(t, s.Check(hashes, 3), "header at height 40")
	undo()
	undo = change(func(r *record) { r.off++ })
	require.ErrorIs(t, s.Check(hashes, 3), ErrCorrupt)
	undo()

	data.data[len(data.data)/2] ^= 1
	require.ErrorIs(t, s.Check(hashes, 3), ErrCorrupt)
	data.data[len(data.data)/2] ^= 1
	require.NoError(t, s.Check(hashes, 3))
}
