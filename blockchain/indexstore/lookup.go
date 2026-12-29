// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync"

	"github.com/btcsuite/btcd/chainhash/v2"
)

// Snapshot is the index at some moment. It must be released.
type Snapshot struct {
	salt   *Salt
	window []*Prepared
	base   *base
}

// Snapshot returns the current index.
func (s *Store) Snapshot() (*Snapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}
	s.base.refs.Add(1)

	return &Snapshot{&s.salt, s.window, s.base}, nil
}

// Release lets go of the files. Nothing may use the snapshot afterwards.
func (s *Snapshot) Release() { s.base.release() }

// Region is a part of a serialized block.
type Region struct {
	Height   int32
	Block    chainhash.Hash
	Off, Len uint32
}

// Fetch reads a part of a block. It is given by the caller, who has the blocks.
type Fetch func(Region) ([]byte, error)

var buffers = sync.Pool{New: func() any {
	b := make([]byte, firstRead)
	return &b
}}

// view is a run of either kind.
type view struct {
	*run
	from  int32
	limit uint32 // groups from here on don't count
}

// newest calls f with every run, from the newest one to the oldest one, until it
// returns false.
func (s *Snapshot) newest(f func(view) (bool, error)) error {
	for i := len(s.window) - 1; i >= 0; i-- {
		b := s.window[i]
		more, err := f(view{b.run, b.Height, b.run.groups})
		if !more || err != nil {
			return err
		}
	}
	for i := len(s.base.runs) - 1; i >= 0; i-- {
		r := &s.base.runs[i]
		more, err := f(view{r.run, r.from, r.limit()})
		if !more || err != nil {
			return err
		}
	}

	return nil
}

// region returns where a group is.
func (v view) region(group uint32) (Region, error) {
	p, err := v.placeOf(group)
	if err != nil {
		return Region{}, err
	}
	hash, err := v.blockHash(p.block)

	return Region{v.from + p.block, hash, p.off, p.end - p.off}, err
}

// Tx looks for a transaction and returns where it is, and its bytes. It returns
// none if there is no such transaction, and the newest one if there are several,
// which is only the case for two old coinbases.
func (s *Snapshot) Tx(id *chainhash.Hash, fetch Fetch) (region Region,
	raw []byte, err error) {

	hash := s.salt.txHash(id)
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	err = s.newest(func(v view) (bool, error) {
		groups, err := v.findTx(hash, *buf)
		if err != nil {
			return false, err
		}
		for _, group := range slices.Backward(groups) {
			if group >= v.limit {
				continue
			}
			at, err := v.region(group)
			if err != nil {
				return false, err
			}
			txs, err := fetch(at)
			if err != nil {
				return false, err
			}
			for off := 0; off < len(txs); {
				got, n, err := parseTx(txs[off:], true)
				if err != nil {
					return false, err
				}
				if got == *id {
					raw = txs[off : off+n : off+n]
					at.Off += uint32(off)
					at.Len = uint32(n)
					region = at

					return false, nil
				}
				off += n
			}
		}

		return true, nil
	})

	return region, raw, err
}

// AddrTx is a transaction that involves an address.
type AddrTx struct {
	// Group has the transaction, and some others before it.
	Group  Region
	Before int
}

// Resolve reads the group and returns where exactly the transaction is, and its
// bytes.
func (a *AddrTx) Resolve(fetch Fetch) (Region, []byte, error) {
	txs, err := fetch(a.Group)
	if err != nil {
		return Region{}, nil, err
	}
	off := 0
	for i := 0; ; i++ {
		_, n, err := parseTx(txs[off:], false)
		if err != nil {
			return Region{}, nil, err
		}
		if i == a.Before {
			at := a.Group
			at.Off += uint32(off)
			at.Len = uint32(n)

			return at, txs[off : off+n : off+n], nil
		}
		off += n
	}
}

// AddrTxs returns some of the transactions that involve an address in the order of
// the chain, or from the newest one on. It leaves out the first ones, and also
// returns how many it has left out, which is fewer than asked for if there aren't
// as many.
//
// What involves an address may be listed under several hashes, and then the others
// are given too. A transaction that is under more than one of them counts once.
func (s *Snapshot) AddrTxs(hash AddrHash, skip, count int, reverse bool,
	more ...AddrHash) ([]AddrTx, int, error) {

	type found struct {
		view
		list

		// union has the slots if they are those of several lists.
		union []uint32
	}
	var (
		hashes = append([]AddrHash{hash}, more...)
		lists  []found
		total  int
	)
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	err := s.newest(func(v view) (bool, error) {
		f := found{view: v}
		for _, h := range hashes {
			l, err := v.findAddr(h, *buf)
			if err != nil {
				return false, err
			}
			l.visible = l.count
			if l.count > 0 && v.limit < v.groups {
				l.visible, err = v.countBelow(
					&l, v.limit*groupSize,
				)
				if err != nil {
					return false, err
				}
			}
			if l.visible == 0 {
				continue
			}
			if f.visible == 0 {
				f.list = l
				continue
			}

			// More than one has entries here. That is rare, so it
			// is fine to read all of them.
			if f.union == nil {
				slots, err := v.slots(&f.list, 0, f.visible)
				if err != nil {
					return false, err
				}
				f.union = slices.Clone(slots)
			}
			slots, err := v.slots(&l, 0, l.visible)
			if err != nil {
				return false, err
			}
			f.union = append(f.union, slots...)
			slices.Sort(f.union)
			f.union = slices.Compact(f.union)
			f.visible = len(f.union)
		}
		if f.visible > 0 {
			lists = append(lists, f)
			total += f.visible
		}

		// Going backwards, the older ones may not be needed.
		return !reverse || total < skip+count, nil
	})
	if err != nil {
		return nil, 0, err
	}
	if skip >= total || count == 0 {
		return nil, min(skip, total), nil
	}
	if !reverse {
		slices.Reverse(lists)
	}

	var txs []AddrTx
	left := skip
	for i := range lists {
		l := &lists[i]
		if left >= l.visible {
			left -= l.visible
			continue
		}
		n := min(count-len(txs), l.visible-left)
		from := left
		if reverse {
			from = l.visible - left - n
		}
		var slots []uint32
		if l.union != nil {
			slots = l.union[from : from+n]
		} else {
			var err error
			slots, err = l.run.slots(&l.list, from, from+n)
			if err != nil {
				return nil, 0, err
			}
		}
		if reverse {
			slots = slices.Clone(slots)
			slices.Reverse(slots)
		}
		for _, slot := range slots {
			at, err := l.region(slot / groupSize)
			if err != nil {
				return nil, 0, err
			}
			txs = append(txs, AddrTx{at, int(slot % groupSize)})
		}
		left = 0
		if len(txs) == count {
			break
		}
	}

	return txs, skip, nil
}

// parseTx returns the length of the first transaction of some bytes, and its ID if
// that is wanted.
func parseTx(b []byte, wantID bool) (id chainhash.Hash, n int, err error) {
	c := cursor{b: b}
	c.skip(4)
	witness := len(b) > 5 && b[4] == 0 && b[5] != 0
	if witness {
		c.skip(2)
	}
	body := c.at
	inputs := c.varint()
	for i := uint64(0); i < inputs && !c.bad; i++ {
		c.skip(36)
		c.skip(c.varint())
		c.skip(4)
	}
	outputs := c.varint()
	for i := uint64(0); i < outputs && !c.bad; i++ {
		c.skip(8)
		c.skip(c.varint())
	}
	end := c.at
	if witness {
		for i := uint64(0); i < inputs && !c.bad; i++ {
			items := c.varint()
			for k := uint64(0); k < items && !c.bad; k++ {
				c.skip(c.varint())
			}
		}
	}
	lock := c.at
	c.skip(4)
	if c.bad {
		return id, 0, ErrCorrupt
	}
	if !wantID {
		return id, c.at, nil
	}
	if !witness {
		return chainhash.DoubleHashH(b[:c.at]), c.at, nil
	}
	h := sha256.New()
	h.Write(b[:4])
	h.Write(b[body:end])
	h.Write(b[lock:c.at])
	first := h.Sum(id[:0])

	return sha256.Sum256(first), c.at, nil
}

// TxStarts returns where each transaction of a serialized block starts.
func TxStarts(block []byte) ([]uint32, error) {
	c := cursor{b: block}
	c.skip(80)
	n := c.varint()
	if c.bad || n > uint64(len(block)) {
		return nil, ErrCorrupt
	}
	starts := make([]uint32, n)
	for i := range starts {
		starts[i] = uint32(c.at)
		_, size, err := parseTx(block[c.at:], false)
		if err != nil {
			return nil, err
		}
		c.at += size
	}
	if c.at != len(block) {
		return nil, ErrCorrupt
	}

	return starts, nil
}

type cursor struct {
	b   []byte
	at  int
	bad bool
}

func (c *cursor) skip(n uint64) {
	if c.bad || n > uint64(len(c.b)-c.at) {
		c.bad = true
		return
	}
	c.at += int(n)
}

func (c *cursor) varint() uint64 {
	at := c.at
	c.skip(1)
	if c.bad || c.b[at] < 0xfd {
		if c.bad {
			return 0
		}

		return uint64(c.b[at])
	}
	size := 2 << (c.b[at] - 0xfd)
	c.skip(uint64(size))
	if c.bad {
		return 0
	}
	var full [8]byte
	copy(full[:], c.b[at+1:at+1+size])

	return binary.LittleEndian.Uint64(full[:])
}
