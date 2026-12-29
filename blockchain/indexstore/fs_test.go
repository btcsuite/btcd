// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
)

var errCrashed = errors.New("crashed")

// inode is the content of a file, and what of it has been synced.
type inode struct {
	data, durable []byte
}

// memFS is a directory in memory that can crash. After a crash, writes that
// weren't synced are there, are missing, or are garbage, each on its own. Changes
// of names that weren't synced have happened or not, each on its own.
type memFS struct {
	mu    sync.Mutex
	names map[string]*inode

	// durable has the names after the last SyncDir, and pending the changes
	// since.
	durable map[string]*inode
	pending []func(map[string]*inode)

	// steps counts the operations that change something. The one with the
	// number crashAt and all later ones fail.
	steps, crashAt int
	open           int
}

func newMemFS() *memFS {
	return &memFS{
		names: map[string]*inode{}, durable: map[string]*inode{},
		crashAt: -1,
	}
}

// step is called with mu held before every change.
func (m *memFS) step() error {
	m.steps++
	if m.crashAt >= 0 && m.steps > m.crashAt {
		return errCrashed
	}

	return nil
}

// crashed returns whether a change has failed.
func (m *memFS) crashed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.crashAt >= 0 && m.steps > m.crashAt
}

func (m *memFS) change(f func(map[string]*inode)) {
	f(m.names)
	m.pending = append(m.pending, f)
}

type memFile struct {
	fs *memFS
	n  *inode
}

func (m *memFS) Create(name string) (file, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.step(); err != nil {
		return nil, err
	}
	n := &inode{}
	m.change(func(d map[string]*inode) { d[name] = n })
	m.open++

	return &memFile{m, n}, nil
}

func (m *memFS) Open(name string) (file, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.names[name]
	if n == nil {
		return nil, os.ErrNotExist
	}
	m.open++

	return &memFile{m, n}, nil
}

func (m *memFS) Size(name string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.names[name]
	if n == nil {
		return 0, os.ErrNotExist
	}

	return int64(len(n.data)), nil
}

func (m *memFS) List() ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for name := range m.names {
		names = append(names, name)
	}
	slices.Sort(names)

	return names, nil
}

func (m *memFS) Rename(from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.step(); err != nil {
		return err
	}
	n := m.names[from]
	m.change(func(d map[string]*inode) {
		delete(d, from)
		d[to] = n
	})

	return nil
}

func (m *memFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.step(); err != nil {
		return err
	}
	if m.names[name] == nil {
		return os.ErrNotExist
	}
	m.change(func(d map[string]*inode) { delete(d, name) })

	return nil
}

func (m *memFS) SyncDir() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.step(); err != nil {
		return err
	}
	for _, f := range m.pending {
		f(m.durable)
	}
	m.pending = nil

	return nil
}

func (f *memFile) ReadAt(b []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if off >= int64(len(f.n.data)) {
		return 0, io.EOF
	}
	n := copy(b, f.n.data[off:])
	if n < len(b) {
		return n, io.EOF
	}

	return n, nil
}

func (f *memFile) WriteAt(b []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.step(); err != nil {
		return 0, err
	}
	if end := int(off) + len(b); end > len(f.n.data) {
		f.n.data = append(
			f.n.data, make([]byte, end-len(f.n.data))...,
		)
	}

	return copy(f.n.data[off:], b), nil
}

func (f *memFile) Sync() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.step(); err != nil {
		return err
	}
	f.n.durable = bytes.Clone(f.n.data)

	return nil
}

func (f *memFile) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.fs.open--

	return nil
}

// crash returns what a restart might find.
func (m *memFS) crash(rng *rand.Rand) *memFS {
	m.mu.Lock()
	defer m.mu.Unlock()
	after := newMemFS()
	for name, n := range m.durable {
		after.names[name] = n
	}
	for _, f := range m.pending {
		if rng.IntN(2) == 0 {
			f(after.names)
		}
	}
	seen := map[*inode]*inode{}
	for name, n := range after.names {
		if seen[n] == nil {
			seen[n] = n.crash(rng)
		}
		after.names[name] = seen[n]
		after.durable[name] = seen[n]
	}

	return after
}

func (n *inode) crash(rng *rand.Rand) *inode {
	data := bytes.Clone(n.durable)
	if !bytes.Equal(n.data, n.durable) {
		switch rng.IntN(4) {
		case 0:
			data = bytes.Clone(n.data)

		case 1:
			data = bytes.Clone(n.data[:rng.IntN(len(n.data)+1)])

		case 2:
			data = bytes.Clone(n.data)
			for i := len(n.durable); i < len(data); i += 512 {
				if rng.IntN(2) == 0 {
					clear(data[i:min(i+512, len(data))])
				}
			}
		}
	}

	return &inode{data: data, durable: bytes.Clone(data)}
}
