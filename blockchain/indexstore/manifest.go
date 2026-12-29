// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
)

const (
	manifestName = "MANIFEST"
	runSuffix    = ".run"

	// manifestMagic starts a manifest and ends with the version. It changes
	// when the files of an older store can't be used anymore.
	manifestMagic = "btcdti\x00\x02"
)

// ErrVersion is returned for a store that another version made.
var ErrVersion = errors.New("index store of another version")

// runEntry locates a run.
type runEntry struct {
	id uint64

	// from is the height of the first block. The run has some number of
	// blocks, of which only the first ones up to use count.
	from, blocks, use int32

	size, indexOff int64
}

// manifest names everything that a store consists of. It is replaced as a whole
// by a rename, which is the one moment at which a commit takes effect.
type manifest struct {
	salt   Salt
	addrs  bool
	nextID uint64
	runs   []runEntry
}

func (m *manifest) encode() []byte {
	le := binary.LittleEndian
	b := append([]byte(manifestMagic), m.salt[:]...)
	flags := byte(0)
	if m.addrs {
		flags = 1
	}
	b = append(b, flags)
	b = le.AppendUint64(b, m.nextID)
	for _, r := range m.runs {
		b = le.AppendUint64(b, r.id)
		b = le.AppendUint32(b, uint32(r.from))
		b = le.AppendUint32(b, uint32(r.blocks))
		b = le.AppendUint32(b, uint32(r.use))
		b = le.AppendUint64(b, uint64(r.size))
		b = le.AppendUint64(b, uint64(r.indexOff))
	}

	return le.AppendUint32(b, crc32.Checksum(b, castagnoli))
}

func decodeManifest(b []byte) (*manifest, error) {
	const (
		fixed = 8 + 16 + 1 + 8
		entry = 8 + 4 + 4 + 4 + 8 + 8
	)
	le := binary.LittleEndian
	if len(b) < fixed+4 || string(b[:7]) != manifestMagic[:7] ||
		crc32.Checksum(b[:len(b)-4], castagnoli) !=
			le.Uint32(b[len(b)-4:]) {

		return nil, fmt.Errorf("%s: %w", manifestName, ErrCorrupt)
	}
	if b[7] != manifestMagic[7] {
		return nil, fmt.Errorf("%s: %w", manifestName, ErrVersion)
	}
	if (len(b)-fixed-4)%entry != 0 {

		return nil, fmt.Errorf("%s: %w", manifestName, ErrCorrupt)
	}
	m := &manifest{
		salt: Salt(b[8:24]), addrs: b[24] != 0, nextID: le.Uint64(b[25:]),
	}
	end := int32(0)
	for b = b[fixed : len(b)-4]; len(b) > 0; b = b[entry:] {
		r := runEntry{
			id: le.Uint64(b), from: int32(le.Uint32(b[8:])),
			blocks:   int32(le.Uint32(b[12:])),
			use:      int32(le.Uint32(b[16:])),
			size:     int64(le.Uint64(b[20:])),
			indexOff: int64(le.Uint64(b[28:])),
		}
		if r.from < end || r.use < 1 || r.use > r.blocks {
			return nil, fmt.Errorf("%s: %w", manifestName,
				ErrCorrupt)
		}
		end = r.from + r.use
		m.runs = append(m.runs, r)
	}

	return m, nil
}

// commit makes a manifest the current one. The files that it names must be
// durable already, except for their names.
func (m *manifest) commit(fs fileSystem) error {
	const tmp = manifestName + ".new"
	if err := writeFile(fs, tmp, m.encode()); err != nil {
		return err
	}
	if err := fs.SyncDir(); err != nil {
		return err
	}
	if err := fs.Rename(tmp, manifestName); err != nil {
		return err
	}

	return fs.SyncDir()
}

func runName(id uint64) string { return fmt.Sprintf("%012d%s", id, runSuffix) }
