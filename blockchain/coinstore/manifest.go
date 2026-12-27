// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
)

const (
	manifestName  = "MANIFEST"
	manifestMagic = "btcdcs\x00\x01"
	spentMagic    = "btcdsp\x00\x01"
)

// runEntry locates a run.
type runEntry struct {
	id    uint64
	shard int
	file  uint64
	off   int64
	n     uint32
	pages uint32
}

// manifest names everything that a store consists of. It is replaced as a whole
// by a rename, which is the one moment at which a commit takes effect.
type manifest struct {
	salt   coindelta.Salt
	height int32
	hash   chainhash.Hash
	nextID uint64
	runs   []runEntry

	// spent has the files with the positions of spent coins. Together they
	// say everything about the runs above.
	spent []uint64
}

func (m *manifest) encode() []byte {
	le := binary.LittleEndian
	b := []byte(manifestMagic)
	b = le.AppendUint64(b, m.salt[0])
	b = le.AppendUint64(b, m.salt[1])
	b = le.AppendUint32(b, uint32(m.height))
	b = append(b, m.hash[:]...)
	b = le.AppendUint64(b, m.nextID)
	b = le.AppendUint32(b, uint32(len(m.runs)))
	for _, r := range m.runs {
		b = le.AppendUint64(b, r.id)
		b = le.AppendUint32(b, uint32(r.shard))
		b = le.AppendUint64(b, r.file)
		b = le.AppendUint64(b, uint64(r.off))
		b = le.AppendUint32(b, r.n)
		b = le.AppendUint32(b, r.pages)
	}
	b = le.AppendUint32(b, uint32(len(m.spent)))
	for _, id := range m.spent {
		b = le.AppendUint64(b, id)
	}

	return le.AppendUint32(b, crc32.Checksum(b, castagnoli))
}

func decodeManifest(b []byte) (*manifest, error) {
	le := binary.LittleEndian
	const fixed = 8 + 16 + 4 + 32 + 8 + 4
	if len(b) < fixed+8 || string(b[:8]) != manifestMagic ||
		crc32.Checksum(b[:len(b)-4], castagnoli) !=
			le.Uint32(b[len(b)-4:]) {

		return nil, fmt.Errorf("%s: %w", manifestName, ErrCorrupt)
	}
	m := &manifest{
		salt:   coindelta.Salt{le.Uint64(b[8:]), le.Uint64(b[16:])},
		height: int32(le.Uint32(b[24:])),
		hash:   chainhash.Hash(b[28:60]),
		nextID: le.Uint64(b[60:]),
	}
	n := le.Uint32(b[68:])
	b = b[fixed : len(b)-4]
	const entry = 8 + 4 + 8 + 8 + 4 + 4
	if uint64(len(b)) < uint64(n)*entry+4 {
		return nil, fmt.Errorf("%s: %w", manifestName, ErrCorrupt)
	}
	for range n {
		m.runs = append(m.runs, runEntry{
			id: le.Uint64(b), shard: int(le.Uint32(b[8:])),
			file: le.Uint64(b[12:]), off: int64(le.Uint64(b[20:])),
			n: le.Uint32(b[28:]), pages: le.Uint32(b[32:]),
		})
		b = b[entry:]
	}
	n = le.Uint32(b)
	b = b[4:]
	if uint64(len(b)) != uint64(n)*8 {
		return nil, fmt.Errorf("%s: %w", manifestName, ErrCorrupt)
	}
	for i := range n {
		m.spent = append(m.spent, le.Uint64(b[8*i:]))
	}

	return m, nil
}

// spentRecord adds spent coins to a run: some positions, or a whole bitmap.
type spentRecord struct {
	run       uint64
	positions []uint32
	bits      bitmap
}

func encodeSpent(records []spentRecord) []byte {
	le := binary.LittleEndian
	b := []byte(spentMagic)
	for _, r := range records {
		b = le.AppendUint64(b, r.run)
		b = le.AppendUint32(b, uint32(len(r.positions)))
		b = le.AppendUint32(b, uint32(len(r.bits)))
		for _, p := range r.positions {
			b = le.AppendUint32(b, p)
		}
		for _, w := range r.bits {
			b = le.AppendUint64(b, w)
		}
	}

	return le.AppendUint32(b, crc32.Checksum(b, castagnoli))
}

// applySpent adds a file's coins to the bitmaps. Runs that are gone are skipped.
func applySpent(b []byte, bitmaps map[uint64]bitmap) error {
	le := binary.LittleEndian
	if len(b) < 12 || string(b[:8]) != spentMagic ||
		crc32.Checksum(b[:len(b)-4], castagnoli) !=
			le.Uint32(b[len(b)-4:]) {

		return ErrCorrupt
	}
	b = b[8 : len(b)-4]
	for len(b) > 0 {
		if len(b) < 16 {
			return ErrCorrupt
		}
		to := bitmaps[le.Uint64(b)]
		positions, words := int(le.Uint32(b[8:])), int(le.Uint32(b[12:]))
		b = b[16:]
		if len(b) < 4*positions+8*words {
			return ErrCorrupt
		}
		for i := range positions {
			p := le.Uint32(b[4*i:])
			if to == nil {
				break
			}
			if int(p/64) >= len(to) {
				return ErrCorrupt
			}
			to.set(p)
		}
		b = b[4*positions:]
		if to != nil && words > len(to) {
			return ErrCorrupt
		}
		for i := range words {
			if to == nil {
				break
			}
			to[i] |= le.Uint64(b[8*i:])
		}
		b = b[8*words:]
	}

	return nil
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

func runName(id uint64) string   { return fmt.Sprintf("%012d.coins", id) }
func spentName(id uint64) string { return fmt.Sprintf("%012d.spent", id) }
