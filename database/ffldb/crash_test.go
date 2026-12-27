// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package ffldb

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/database/internal/treap"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

// diskFile has the content of a file, of which the first bytes are durable.
type diskFile struct {
	data   []byte
	synced int
}

// crashDisk is a storage that now and then records what a crash at that moment
// would leave behind.
type crashDisk struct {
	storage.Storage

	mu        sync.Mutex
	rng       *rand.Rand
	files     map[storage.FileDesc]*diskFile
	meta      storage.FileDesc
	committed int
	images    []crashImage
}

// crashImage is what is left after a crash.
type crashImage struct {
	files     map[storage.FileDesc][]byte
	meta      storage.FileDesc
	committed int
}

func newCrashDisk() *crashDisk {
	return &crashDisk{
		Storage: storage.NewMemStorage(),
		rng:     rand.New(rand.NewPCG(1, 1)),
		files:   make(map[storage.FileDesc]*diskFile),
	}
}

// step is called before each change, with the lock held.
func (d *crashDisk) step() {
	if d.meta.Zero() || d.rng.IntN(20) != 0 {
		return
	}
	image := crashImage{
		files: make(map[storage.FileDesc][]byte), meta: d.meta,
		committed: d.committed,
	}
	for fd, f := range d.files {
		// Any part of what isn't durable may have been written.
		n := f.synced + d.rng.IntN(len(f.data)-f.synced+1)
		image.files[fd] = slices.Clone(f.data[:n])
	}
	d.images = append(d.images, image)
}

func (d *crashDisk) Create(fd storage.FileDesc) (storage.Writer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.step()
	w, err := d.Storage.Create(fd)
	if err != nil {
		return nil, err
	}
	f := new(diskFile)
	d.files[fd] = f

	return &crashWriter{w, d, f}, nil
}

func (d *crashDisk) SetMeta(fd storage.FileDesc) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.step()
	d.meta = fd

	return d.Storage.SetMeta(fd)
}

func (d *crashDisk) Remove(fd storage.FileDesc) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.step()
	delete(d.files, fd)

	return d.Storage.Remove(fd)
}

type crashWriter struct {
	storage.Writer
	d *crashDisk
	f *diskFile
}

func (w *crashWriter) Write(p []byte) (int, error) {
	w.d.mu.Lock()
	defer w.d.mu.Unlock()
	w.d.step()
	w.f.data = append(w.f.data, p...)

	return w.Writer.Write(p)
}

func (w *crashWriter) Sync() error {
	w.d.mu.Lock()
	defer w.d.mu.Unlock()
	w.d.step()
	w.f.synced = len(w.f.data)

	return w.Writer.Sync()
}

// open returns the rows that leveldb finds after the crash.
func (c *crashImage) open(t *testing.T) map[string]string {
	disk := storage.NewMemStorage()
	for fd, data := range c.files {
		w, err := disk.Create(fd)
		require.NoError(t, err)
		_, err = w.Write(data)
		require.NoError(t, err)
		require.NoError(t, w.Close())
	}
	require.NoError(t, disk.SetMeta(c.meta))
	ldb, err := leveldb.Open(disk, ldbOptions(false))
	require.NoError(t, err)
	defer func() { require.NoError(t, ldb.Close()) }()

	rows := make(map[string]string)
	iter := ldb.NewIterator(nil, nil)
	defer iter.Release()
	for iter.Next() {
		rows[string(iter.Key())] = string(iter.Value())
	}
	require.NoError(t, iter.Error())

	return rows
}

// TestCommitCrash ensures that commits are atomic, and durable once they return,
// with the options that databases are opened with.
func TestCommitCrash(t *testing.T) {
	// Smaller tables make for more compactions. The ratios are the same.
	const scale = 256
	opts := ldbOptions(false)
	opts.BlockSize = 1024
	opts.WriteBuffer = opts.GetWriteBuffer() / scale
	opts.CompactionTableSize = opts.GetCompactionTableSize(0) / scale
	opts.CompactionTotalSize = int(opts.GetCompactionTotalSize(0)) / scale

	disk := newCrashDisk()
	ldb, err := leveldb.Open(disk, opts)
	require.NoError(t, err)
	cache := newDbCache(ldb, nil, nil, defaultCacheSize, defaultFlushSecs)

	// states has the rows after each commit.
	rng := rand.New(rand.NewPCG(2, 2))
	states := []map[string]string{{}}
	for i := range 40 {
		state := maps.Clone(states[i])
		put, remove := treap.NewMutable(), treap.NewMutable()
		for range 1500 {
			key := fmt.Sprintf("%08x", rng.IntN(20_000)*0x9e37)
			value := fmt.Sprintf("%064d", rng.Int())
			if rng.IntN(5) < 2 {
				put.Delete([]byte(key))
				remove.Put([]byte(key), nil)
				delete(state, key)
			} else {
				remove.Delete([]byte(key))
				put.Put([]byte(key), []byte(value))
				state[key] = value
			}
		}
		states = append(states, state)
		require.NoError(t, cache.commitTreaps(put, remove))
		disk.mu.Lock()
		disk.committed++
		disk.mu.Unlock()
	}
	require.NoError(t, ldb.Close())
	require.Greater(t, len(disk.images), 50)
	for i, image := range disk.images {
		rows := image.open(t)
		if maps.Equal(rows, states[image.committed]) {
			continue
		}

		// The commit that was going on may have been finished.
		require.Less(t, image.committed+1, len(states), "image %d", i)
		require.True(t, maps.Equal(rows, states[image.committed+1]),
			"image %d after %d commits", i, image.committed)
	}
}
