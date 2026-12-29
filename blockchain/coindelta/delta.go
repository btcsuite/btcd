// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sync"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// shardBits is the number of leading key hash bits that pick a shard.
	shardBits = 7

	// NumShards is the number of independent key ranges in a Delta. A
	// merge of two deltas is NumShards merges that share no state.
	NumShards = 1 << shardBits
)

var (
	// ErrDoubleSpend is returned when two inputs spend the same output.
	ErrDoubleSpend = errors.New("output spent twice")

	// ErrDuplicateCreate is returned when an output is created while an
	// earlier output with the same outpoint is still unspent.
	ErrDuplicateCreate = errors.New("unspent output created again")

	// ErrMissingCoin is returned when an input spends an output that no
	// earlier block leaves unspent.
	ErrMissingCoin = errors.New("spent output does not exist")

	// ErrNotAdjacent is returned when the operands of a merge don't cover
	// adjacent block ranges, in order.
	ErrNotAdjacent = errors.New("deltas are not adjacent")
)

// OutpointError is a consensus failure of one outpoint.
type OutpointError struct {
	// Err is ErrDoubleSpend, ErrDuplicateCreate or ErrMissingCoin.
	Err error

	// Outpoint is the output the failure is about.
	Outpoint wire.OutPoint
}

// Error implements the error interface.
func (e *OutpointError) Error() string {
	return fmt.Sprintf("%v: %v", e.Outpoint, e.Err)
}

// Unwrap returns the kind of failure.
func (e *OutpointError) Unwrap() error {
	return e.Err
}

// Salt is the per-node secret that keys the outpoint hash. Runs sort by that
// hash, so a peer that can't predict it can't aim its transactions at a single
// shard or at a single hash bucket.
type Salt [2]uint64

// key maps an outpoint to the 64-bit value that runs sort by. The full outpoint
// breaks ties, so a collision costs time but never correctness.
func (s *Salt) key(h *chainhash.Hash, index uint32) uint64 {
	le := binary.LittleEndian
	a := le.Uint64(h[0:8]) ^ s[0]
	b := le.Uint64(h[8:16]) ^ s[1] ^ uint64(index)
	hi, lo := bits.Mul64(a, b|1)
	c := le.Uint64(h[16:24]) ^ hi
	d := le.Uint64(h[24:32]) ^ lo ^ uint64(index)<<32
	hi, lo = bits.Mul64(c^s[1], (d^s[0])|1)

	return hi ^ lo
}

// Hash returns the value that runs sort an outpoint by. Its leading bits pick the
// shard. Another store that sorts by it too can take over a delta without
// sorting it again.
func (s Salt) Hash(op *wire.OutPoint) uint64 { return s.key(&op.Hash, op.Index) }

// Coin is an output together with what a later spend of it needs to know about
// its creation.
type Coin struct {
	// Value is the output's amount in satoshis.
	Value int64

	// Height is the height of the block that created the output.
	Height int32

	// CoinBase is whether a coinbase transaction created the output.
	CoinBase bool

	// PkScript is the output's script. It is borrowed from a buffer or a block,
	// and must not be modified.
	PkScript []byte
}

// Spender names the input that spends an output.
type Spender struct {
	// Height is the height of the spending block.
	Height int32

	// Tx is the index of the spending transaction in its block.
	Tx uint32

	// Input is the index of the input in its transaction.
	Input uint32
}

// Match is a spend joined with the coin it spends. Every input of a valid
// chain is matched exactly once, by whichever build or merge first sees both
// sides.
type Match struct {
	Outpoint wire.OutPoint
	Coin     Coin
	Spender  Spender
}

// Matcher receives the matches of a build or a merge, many at a time and in no
// useful order. It is called from many goroutines at once. It may reorder the
// slice, but must not retain it or the scripts, which are only borrowed.
type Matcher func([]Match) error

// Each returns a Matcher that calls fn with every match.
func Each(fn func(*Match) error) Matcher {
	return func(matches []Match) error {
		for i := range matches {
			if err := fn(&matches[i]); err != nil {
				return err
			}
		}

		return nil
	}
}

// batchSize is how many matches go to a Matcher at once. Nearly all matches of a
// merge are for the same few hundred blocks, so handing them over one by one would
// have all threads wait for the same lock.
const batchSize = 512

// batch collects matches for a Matcher.
type batch struct {
	match Matcher
	list  []Match
}

var batches = sync.Pool{New: func() any {
	return &batch{list: make([]Match, 0, batchSize)}
}}

// newBatch returns an empty batch. It must be freed.
func newBatch(match Matcher) *batch {
	b := batches.Get().(*batch)
	b.match = match

	return b
}

// free drops the matches that are left, if an error made them useless.
func (b *batch) free() {
	clear(b.list)
	b.match, b.list = nil, b.list[:0]
	batches.Put(b)
}

// next adds a match, which the caller has to fill in. It first hands over the batch if
// that is full. A Match is put together in its place, since copying one takes longer than
// the rest of a merge.
func (b *batch) next() (*Match, error) {
	if len(b.list) == batchSize {
		if err := b.flush(); err != nil {
			return nil, err
		}
	}
	b.list = b.list[:len(b.list)+1]

	return &b.list[len(b.list)-1], nil
}

// addPair adds the match of the current entries of two readers, a create and a spend.
func (b *batch) addPair(c, s *reader) error {
	if b.match == nil {
		return nil
	}
	m, err := b.next()
	if err != nil {
		return err
	}
	copy(m.Outpoint.Hash[:], c.buf[c.pos:])
	m.Outpoint.Index = c.index
	if err := c.coin(&m.Coin); err != nil {
		return err
	}

	return s.spender(&m.Spender)
}

// flush hands over the matches that are left.
func (b *batch) flush() error {
	if len(b.list) == 0 {
		return nil
	}
	var err error
	if b.match != nil {
		err = b.match(b.list)
	}
	clear(b.list)
	b.list = b.list[:0]

	return err
}

// Delta is the net effect of a range of consecutive blocks on the set of
// unspent outputs. It is immutable.
//
// Outputs that are created and spent within the range have already been
// matched, and leave no trace. A delta that starts at the first block and has
// no unresolved spends is the UTXO set at its end.
//
// The entries are in memory, or in a file if Store wrote them there. Both kinds
// merge the same way.
type Delta struct {
	from, to int32
	shards   [NumShards]run

	numCreates, numSpends int

	// salt is what the shards are sorted with.
	salt Salt

	// file holds the entries instead of shards, if it is set.
	file *deltaFile
}

// From is the height of the first block of the range.
func (d *Delta) From() int32 { return d.from }

// To is the height after the last block of the range.
func (d *Delta) To() int32 { return d.to }

// NumCreates is the number of outputs the range leaves unspent.
func (d *Delta) NumCreates() int { return d.numCreates }

// NumSpends is the number of spends of outputs from before the range.
func (d *Delta) NumSpends() int { return d.numSpends }

// Range is the range of blocks that the delta covers.
func (d *Delta) Range() Range { return Range{d.from, d.to} }

// Salt is the salt that the entries are sorted with.
func (d *Delta) Salt() Salt { return d.salt }

// openCreates starts to read the creates of a shard. See reader for release.
func (d *Delta) openCreates(r *reader, shard int, release func() error) {
	if d.file != nil {
		sec := &d.file.shards[shard].creates
		r.openFile(d.salt, d.file.f, sec, release)
		return
	}
	r.openMemory(d.salt, &d.shards[shard].creates)
}

// openSpends starts to read the spends of a shard.
func (d *Delta) openSpends(r *reader, shard int) {
	if d.file != nil {
		r.openFile(d.salt, d.file.f, &d.file.shards[shard].spends, nil)
		return
	}
	r.openMemory(d.salt, &d.shards[shard].spends)
}

// size returns the number of bytes of a shard's creates and spends.
func (d *Delta) size(shard int) (int64, int64) {
	if d.file != nil {
		s := &d.file.shards[shard]
		return s.creates.length, s.spends.length
	}
	s := &d.shards[shard]

	return int64(len(s.creates.data)), int64(len(s.spends.data))
}

// scratch is the memory for merging one shard. Without reusing it, the merges
// would make most of the garbage of a sync.
type scratch struct {
	leftCreates, leftSpends, rightCreates, rightSpends reader
	creates, spends                                    writer

	// prefix has the creates that spends are resolved with.
	prefix []reader
}

// maxScratch is about how large the results may be whose memory is kept.
const maxScratch = 32 << 20

var scratches = sync.Pool{New: func() any { return new(scratch) }}

func (s *scratch) free() {
	s.leftCreates.close()
	s.leftSpends.close()
	s.rightCreates.close()
	s.rightSpends.close()
	s.creates.close()
	s.spends.close()
	for i := range s.prefix {
		s.prefix[i].close()
	}
	if cap(s.creates.buf)+cap(s.spends.buf) <= maxScratch {
		scratches.Put(s)
	}
}

// count sets the number of entries from the shards.
func (d *Delta) count() {
	d.numCreates, d.numSpends = 0, 0
	for i := range d.shards {
		d.numCreates += d.shards[i].creates.count
		d.numSpends += d.shards[i].spends.count
	}
}

// ForEachCoin calls fn with every output the range leaves unspent. The script only
// lasts until fn returns.
func (d *Delta) ForEachCoin(fn func(wire.OutPoint, Coin) error) error {
	return Serial(NumShards, func(i int) error {
		return d.ForEachCoinIn(i, fn)
	})
}

// ForEachCoinIn calls fn with the unspent outputs of one of the NumShards
// shards. Shards are independent and can be read at once. The outputs come in the
// order of Salt.Hash, and those of a shard before those of the next one.
func (d *Delta) ForEachCoinIn(i int,
	fn func(wire.OutPoint, Coin) error) error {

	tmp := scratches.Get().(*scratch)
	defer tmp.free()
	r := &tmp.leftCreates
	for d.openCreates(r, i, nil); r.ok; r.next() {
		var coin Coin
		if err := r.coin(&coin); err != nil {
			return err
		}
		if err := fn(r.outpoint(), coin); err != nil {
			return err
		}
	}

	return r.err
}

// ForEachSpend calls fn with every spend that the range can't resolve.
func (d *Delta) ForEachSpend(fn func(wire.OutPoint, Spender) error) error {
	return Serial(NumShards, func(i int) error {
		return d.ForEachSpendIn(i, fn)
	})
}

// ForEachSpendIn is to ForEachSpend what ForEachCoinIn is to ForEachCoin.
func (d *Delta) ForEachSpendIn(i int,
	fn func(wire.OutPoint, Spender) error) error {

	tmp := scratches.Get().(*scratch)
	defer tmp.free()
	r := &tmp.leftSpends
	for d.openSpends(r, i); r.ok; r.next() {
		var by Spender
		if err := r.spender(&by); err != nil {
			return err
		}
		if err := fn(r.outpoint(), by); err != nil {
			return err
		}
	}

	return r.err
}

// mergeShard computes one shard of the delta that covers left's blocks followed by
// right's. The result goes to tmp.creates and tmp.spends, which must be open.
//
// Each outpoint is decided on its own, by what the two sides know about it:
//
//	left creates, right spends    the pair is matched and disappears
//	both create                   ErrDuplicateCreate
//	both spend                    ErrDoubleSpend
//	otherwise                     the entry is carried over
//
// In particular a spend on the left is not matched with a create on the
// right, since that spend came first. It stays unresolved, and no delta that
// starts at the first block will ever resolve it.
//
// All of that takes a single pass over the four lists, of which only the current
// blocks have to be in memory.
func mergeShard(left, right *Delta, shard int, tmp *scratch, match Matcher) error {
	matches := newBatch(match)
	defer matches.free()

	lc, ls := &tmp.leftCreates, &tmp.leftSpends
	rc, rs := &tmp.rightCreates, &tmp.rightSpends
	left.openCreates(lc, shard, matches.flush)
	left.openSpends(ls, shard)
	right.openCreates(rc, shard, nil)
	right.openSpends(rs, shard)

	// A reader that has failed looks like one at its end, so the errors come
	// first in any case.
	failed := func() error { return cmp.Or(lc.err, ls.err, rc.err, rs.err) }

	// Join left's creates with right's spends. What survives is merged with
	// right's creates and left's spends.
	for lc.ok || rs.ok {
		order := -1
		if !lc.ok {
			order = 1
		} else if rs.ok {
			order = lc.compare(rs)
		}

		var err error
		switch {
		case order < 0:
			err = moveUpTo(&tmp.creates, rc, lc, ErrDuplicateCreate)

		case order > 0:
			err = moveUpTo(&tmp.spends, ls, rs, ErrDoubleSpend)

		default:
			err = matches.addPair(lc, rs)
			lc.next()
			rs.next()
		}
		if err != nil {
			return cmp.Or(failed(), err)
		}
	}
	for ; rc.ok; rc.next() {
		if err := tmp.creates.add(rc.entry()); err != nil {
			return err
		}
	}
	for ; ls.ok; ls.next() {
		if err := tmp.spends.add(ls.entry()); err != nil {
			return err
		}
	}

	return cmp.Or(failed(), matches.flush())
}

// moveUpTo moves the entries of from that come before the one of last, and then that
// one. An entry of both is an error of the given kind.
func moveUpTo(w *writer, from, last *reader, kind error) error {
	for from.ok {
		order := from.compare(last)
		if order == 0 {
			return &OutpointError{kind, last.outpoint()}
		}
		if order > 0 {
			break
		}
		if err := w.add(from.entry()); err != nil {
			return err
		}
		from.next()
	}
	if err := w.add(last.entry()); err != nil {
		return err
	}
	last.next()

	return nil
}

// resolveShard reports the match of every spend in one shard of d with its coin in one
// of the deltas of prefix. All of them are read in step.
func resolveShard(prefix []*Delta, d *Delta, shard int, tmp *scratch,
	match Matcher, partial bool) error {

	matches := newBatch(match)
	defer matches.free()

	s := &tmp.leftSpends
	d.openSpends(s, shard)
	if missing := len(prefix) - len(tmp.prefix); missing > 0 {
		tmp.prefix = append(tmp.prefix, make([]reader, missing)...)
	}
	creates := tmp.prefix[:len(prefix)]
	for i, p := range prefix {
		p.openCreates(&creates[i], shard, matches.flush)
	}

	for ; s.ok; s.next() {
		found := false
		for i := range creates {
			c := &creates[i]
			order := 1
			for c.ok {
				if order = c.compare(s); order >= 0 {
					break
				}
				c.next()
			}
			switch {
			case c.err != nil:
				return c.err

			case !c.ok || order > 0:
				continue

			case found:
				return &OutpointError{
					ErrDuplicateCreate, s.outpoint(),
				}
			}
			found = true
			if err := matches.addPair(c, s); err != nil {
				return err
			}
			c.next()
		}
		if !found && !partial {
			return &OutpointError{ErrMissingCoin, s.outpoint()}
		}
	}

	return cmp.Or(s.err, matches.flush())
}

// Merge returns the delta of left's blocks followed by right's, and reports
// every spend that it resolves to match. The two must be adjacent. Neither is
// modified. The shards are merged by par. The result is in memory; that of
// Store.Merge may be on disk.
func Merge(left, right *Delta, match Matcher, par Parallel) (*Delta, error) {
	if err := adjacent(left, right); err != nil {
		return nil, err
	}

	out := &Delta{from: left.from, to: right.to, salt: left.salt}
	err := par(NumShards, func(i int) error {
		tmp := scratches.Get().(*scratch)
		defer tmp.free()

		tmp.creates.open()
		tmp.spends.open()
		if err := mergeShard(left, right, i, tmp, match); err != nil {
			return err
		}
		out.shards[i] = run{tmp.creates.inMemory(), tmp.spends.inMemory()}

		return nil
	})
	if err != nil {
		return nil, err
	}
	out.count()

	return out, nil
}

// adjacent returns an error unless right begins where left ends.
func adjacent(left, right *Delta) error {
	if left.to == right.from {
		return nil
	}

	return fmt.Errorf("%w: [%d, %d) and [%d, %d)", ErrNotAdjacent, left.from,
		left.to, right.from, right.to)
}

// Parallel runs task(0) to task(n-1), in any order and on any goroutines, and
// returns the error of one of the tasks that failed.
type Parallel func(n int, task func(int) error) error

// Serial is a Parallel that runs the tasks one after another.
func Serial(n int, task func(int) error) error {
	for i := range n {
		if err := task(i); err != nil {
			return err
		}
	}

	return nil
}
