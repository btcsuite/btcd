// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// ErrReadOnly is returned for an attempt to store a block in bitcoind's files.
var ErrReadOnly = errors.New("bitcoind's files are only read")

// bitcoindRecord is the size of what precedes each block in bitcoind's files: the
// magic of the network and the size of the block.
const bitcoindRecord = 4 + 4

// BitcoindBlocks reads the block files of a bitcoind, which may be running. It
// opens them only for reading, and uses none of bitcoind's databases. Like those
// of an Archive, the blocks are not trusted.
type BitcoindBlocks struct {
	files []string
	key   [8]byte
	index map[chainhash.Hash]bitcoindBlock
	bytes int64

	// hashAt returns the hash of the block at a height. See Use.
	hashAt func(int32) (*chainhash.Hash, error)
}

type bitcoindBlock struct {
	header wire.BlockHeader
	offset int64
	file   uint32
	size   uint32
}

// OpenBitcoindBlocks finds all blocks in the blocks directory of a bitcoind. It
// leaves out the last file, which bitcoind may be writing to.
func OpenBitcoindBlocks(dir string, net wire.BitcoinNet) (*BitcoindBlocks,
	error) {

	b := &BitcoindBlocks{index: make(map[chainhash.Hash]bitcoindBlock)}

	// The names have at least five digits, and more after file 99999. There
	// are gaps if old files were pruned, but then the headers don't connect.
	for {
		path := filepath.Join(
			dir, fmt.Sprintf("blk%05d.dat", len(b.files)),
		)
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return nil, err
		}
		b.files = append(b.files, path)
	}
	if len(b.files) < 2 {
		return nil, fmt.Errorf("%s has %d block files, and the last one "+
			"can't be used", dir, len(b.files))
	}
	b.files = b.files[:len(b.files)-1]

	// Newer versions hide the content from virus scanners.
	key, err := os.ReadFile(filepath.Join(dir, "xor.dat"))
	if err == nil && len(key) != len(b.key) {
		err = fmt.Errorf("%w: xor.dat has %d bytes", ErrCorrupt, len(key))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	copy(b.key[:], key)

	return b, b.scan(net)
}

// scan reads the headers of all blocks.
func (b *BitcoindBlocks) scan(net wire.BitcoinNet) error {
	var (
		found = make([][]bitcoindBlock, len(b.files))
		errs  = make([]error, 4*runtime.GOMAXPROCS(0))
		next  atomic.Int64
		wg    sync.WaitGroup
	)
	for w := range errs {
		wg.Go(func() {
			for errs[w] == nil {
				i := int(next.Add(1) - 1)
				if i >= len(b.files) {
					return
				}
				found[i], errs[w] = b.scanFile(uint32(i), net)
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, blocks := range found {
		for _, block := range blocks {
			hash := block.header.BlockHash()
			if _, ok := b.index[hash]; !ok {
				b.bytes += int64(block.size)
			}
			b.index[hash] = block
		}
	}

	return nil
}

func (b *BitcoindBlocks) scanFile(file uint32,
	net wire.BitcoinNet) ([]bitcoindBlock, error) {

	f, err := os.Open(b.files[file])
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	var (
		blocks []bitcoindBlock
		buf    [bitcoindRecord + wire.MaxBlockHeaderPayload]byte
		offset int64
	)
	for {
		_, err := f.ReadAt(buf[:], offset)
		if errors.Is(err, io.EOF) {
			return blocks, nil
		}
		if err != nil {
			return nil, err
		}
		b.unmask(buf[:], offset)

		// Zeros fill the end of a file that was not used up.
		magic := binary.LittleEndian.Uint32(buf[:])
		if magic == 0 {
			return blocks, nil
		}
		size := binary.LittleEndian.Uint32(buf[4:])
		offset += bitcoindRecord
		if magic != uint32(net) || size > maxRecord ||
			size < wire.MaxBlockHeaderPayload ||
			offset+int64(size) > info.Size() {

			return nil, fmt.Errorf("%w: no block of %v at offset %d "+
				"of %s", ErrCorrupt, net, offset-bitcoindRecord,
				b.files[file])
		}
		block := bitcoindBlock{offset: offset, file: file, size: size}
		err = block.header.Deserialize(
			strings.NewReader(string(buf[bitcoindRecord:])),
		)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, block)
		offset += int64(size)
	}
}

// unmask undoes the masking of what was read at an offset.
func (b *BitcoindBlocks) unmask(buf []byte, offset int64) {
	if b.key == [8]byte{} {
		return
	}
	for i := range buf {
		buf[i] ^= b.key[(offset+int64(i))%int64(len(b.key))]
	}
}

// Headers returns the headers of all blocks that descend from the genesis block,
// each one after its parent.
func (b *BitcoindBlocks) Headers(genesis chainhash.Hash) []*wire.BlockHeader {
	children := make(map[chainhash.Hash][]chainhash.Hash, len(b.index))
	for hash, block := range b.index {
		parent := block.header.PrevBlock
		children[parent] = append(children[parent], hash)
	}
	var (
		headers = make([]*wire.BlockHeader, 0, len(b.index))
		next    = []chainhash.Hash{genesis}
	)
	for len(next) > 0 {
		hash := next[0]
		next = append(next[1:], children[hash]...)
		if hash != genesis {
			header := b.index[hash].header
			headers = append(headers, &header)
		}
	}

	return headers
}

// Use sets the chain that Get takes its heights from. It must be called before
// Get.
func (b *BitcoindBlocks) Use(hashAt func(int32) (*chainhash.Hash, error)) {
	b.hashAt = hashAt
}

// Len returns the number of blocks, which includes stale ones.
func (b *BitcoindBlocks) Len() int { return len(b.index) }

// Bytes returns the size of all blocks.
func (b *BitcoindBlocks) Bytes() int64 { return b.bytes }

// Has implements BlockStore.
func (b *BitcoindBlocks) Has(_ int32, hash *chainhash.Hash) bool {
	_, ok := b.index[*hash]
	return ok
}

// Get implements BlockStore.
func (b *BitcoindBlocks) Get(height int32) ([]byte, error) {
	hash, err := b.hashAt(height)
	if err != nil {
		return nil, err
	}
	block, ok := b.index[*hash]
	if !ok {
		return nil, fmt.Errorf("no block for height %d in bitcoind's "+
			"files", height)
	}

	// Thousands of files may be too many to keep open.
	f, err := os.Open(b.files[block.file])
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, block.size)
	if _, err := f.ReadAt(buf, block.offset); err != nil {
		return nil, err
	}
	b.unmask(buf, block.offset)
	if blockHash(buf) != *hash {
		return nil, fmt.Errorf("block at height %d: %w", height,
			ErrCorrupt)
	}

	return buf, nil
}

// Put implements BlockStore. It always fails.
func (b *BitcoindBlocks) Put(int32, []byte) error { return ErrReadOnly }

// Sync implements BlockStore. There is nothing to do.
func (b *BitcoindBlocks) Sync() error { return nil }
