// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/netsync/blockfetch"
	"github.com/btcsuite/btcd/peer"
)

// maxBadBlocks limits the failed blocks that are kept in memory, and the ones that
// are saved in a sync, since peers can send any number of them.
const maxBadBlocks = 4

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// origin tells where a block came from. The checksum is that of its bytes when they
// had just passed the checksum of the message, so a block that fails its check with
// another one was damaged on this machine.
type origin struct {
	peer     blockfetch.PeerID
	remote   *peer.Peer
	checksum uint32
}

func newOrigin(id blockfetch.PeerID, remote *peer.Peer, raw []byte) origin {
	return origin{id, remote, crc32.Checksum(raw, castagnoli)}
}

func (o origin) String() string {
	return fmt.Sprintf("peer %d, %s %s", o.peer, o.remote.Addr(),
		o.remote.UserAgent())
}

// badBlocks keeps the bytes of blocks that failed their check, until the same block
// comes from another peer and shows what was wrong with them.
type badBlocks struct {
	// dir is where the first bad blocks are saved, unless it is empty.
	dir string

	// check repeats the check of a block.
	check func(int32, *btcutil.Block) error

	mu     sync.Mutex
	blocks map[int32]badBlock
	saved  int
}

type badBlock struct {
	raw  []byte
	from string
}

func (b *badBlocks) failed(task checkTask, reason error) {
	raw, err := task.block.Bytes()
	if err != nil {
		return
	}
	log.Warnf("block %v at height %d from %v: %v", task.block.Hash(),
		task.height, task.origin, reason)
	switch {
	case crc32.Checksum(raw, castagnoli) != task.origin.checksum:
		log.Errorf("block at height %d: its bytes changed in memory "+
			"after they arrived. Either the memory of this machine "+
			"or btcd is faulty", task.height)

	case b.repeat(task.height, raw) == nil:
		log.Errorf("block at height %d: the same bytes are valid when "+
			"they are checked again. Either this machine or btcd "+
			"is faulty, and not the peer", task.height)

	default:
		log.Infof("block at height %d: its %d bytes are the ones that "+
			"the peer sent", task.height, len(raw))
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.save(task, raw)
	if len(b.blocks) >= maxBadBlocks {
		return
	}
	if b.blocks == nil {
		b.blocks = make(map[int32]badBlock)
	}
	b.blocks[task.height] = badBlock{raw, task.origin.String()}
}

// repeat checks a block again, from a copy of its bytes and with nothing that the
// first check has decoded or hashed.
func (b *badBlocks) repeat(height int32, raw []byte) error {
	block, err := btcutil.NewBlockFromBytes(slices.Clone(raw))
	if err != nil {
		return err
	}
	block.SetHeight(height)

	return b.check(height, block)
}

// save writes a bad block to a file. The sync goes on if that fails.
func (b *badBlocks) save(task checkTask, raw []byte) {
	if b.dir == "" || b.saved >= maxBadBlocks {
		return
	}
	b.saved++
	path := filepath.Join(b.dir, fmt.Sprintf("badblock-%d-%08x.raw",
		task.height, crc32.Checksum(raw, castagnoli)))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		log.Warnf("can't save the bad block at height %d: %v",
			task.height, err)
		return
	}
	log.Infof("block at height %d: saved as %s", task.height, path)
}

func (b *badBlocks) passed(task checkTask) {
	b.mu.Lock()
	bad, ok := b.blocks[task.height]
	delete(b.blocks, task.height)
	b.mu.Unlock()
	if !ok {
		return
	}
	raw, err := task.block.Bytes()
	if err != nil {
		return
	}
	log.Infof("block at height %d is valid from %v. The bad one from %s "+
		"was: %s", task.height, task.origin, bad.from,
		difference(bad.raw, raw))
}

// difference describes how the bytes of a bad block differ from the good one.
func difference(bad, good []byte) string {
	num, first, last := 0, 0, 0
	for i := range min(len(bad), len(good)) {
		if bad[i] == good[i] {
			continue
		}
		if num == 0 {
			first = i
		}
		num++
		last = i
	}
	sizes := fmt.Sprintf("%d bytes", len(good))
	if len(bad) != len(good) {
		sizes = fmt.Sprintf("%d bytes instead of %d", len(bad), len(good))
	}
	if num == 0 && len(bad) == len(good) {
		return "the same bytes, so the check went wrong and not the block"
	}
	if num == 0 {
		return sizes + ", and the same up to the end of the shorter one"
	}

	// This is enough to tell a flipped bit from a lost sector or a changed
	// transaction.
	const most = 32
	end := min(last+1, first+most)

	return fmt.Sprintf("%s, %d of them changed, at offsets %d to %d, which "+
		"start with %x instead of %x", sizes, num, first, last,
		bad[first:end], good[first:end])
}
