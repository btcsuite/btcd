// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"io"
	"os"
	"path/filepath"
)

// file is an open file. ReadAt may be called from many goroutines.
type file interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
	Sync() error
}

// fileSystem has the operations that a store needs in its directory. The tests
// have one that forgets what wasn't synced.
type fileSystem interface {
	// Create makes an empty file, and replaces one of the same name.
	Create(name string) (file, error)
	Open(name string) (file, error)
	Size(name string) (int64, error)
	List() ([]string, error)
	Rename(from, to string) error
	Remove(name string) error

	// SyncDir makes the names of the directory durable.
	SyncDir() error
}

// osDir is a directory of the operating system.
type osDir string

func (d osDir) path(name string) string { return filepath.Join(string(d), name) }

func (d osDir) Create(name string) (file, error) {
	f, err := os.OpenFile(
		d.path(name), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600,
	)
	if err != nil {
		return nil, err
	}

	return f, nil
}

func (d osDir) Open(name string) (file, error) {
	f, err := os.Open(d.path(name))
	if err != nil {
		return nil, err
	}

	return f, nil
}

func (d osDir) Size(name string) (int64, error) {
	info, err := os.Stat(d.path(name))
	if err != nil {
		return 0, err
	}

	return info.Size(), nil
}

func (d osDir) List() ([]string, error) {
	entries, err := os.ReadDir(string(d))
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}

	return names, err
}

func (d osDir) Rename(from, to string) error {
	return os.Rename(d.path(from), d.path(to))
}

func (d osDir) Remove(name string) error { return os.Remove(d.path(name)) }

func (d osDir) SyncDir() error {
	f, err := os.Open(string(d))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	return f.Sync()
}

// readFile returns the content of a file.
func readFile(fs fileSystem, name string) ([]byte, error) {
	size, err := fs.Size(name)
	if err != nil {
		return nil, err
	}
	f, err := fs.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, size)
	if n, err := f.ReadAt(b, 0); n < len(b) {
		return nil, err
	}

	return b, nil
}

// writeFile writes a new file and makes its content durable, but not its name.
func writeFile(fs fileSystem, name string, b []byte) error {
	f, err := fs.Create(name)
	if err != nil {
		return err
	}
	_, err = f.WriteAt(b, 0)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}

	return err
}
