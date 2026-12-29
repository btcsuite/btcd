// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coindelta

import (
	"bytes"
	"cmp"
	"errors"
	"math"
	"math/bits"
	"slices"
	"sync"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// item is an entry in builder.data.
type item struct {
	hash uint64
	at   uint32

	// size is the number of bytes, or zero for an output that was spent.
	size uint32
}

// builder has the state of a build. Its memory is used again, which saves about as much
// garbage as the blocks themselves are.
type builder struct {
	salt Salt

	// data has the entries of all outputs, and of the spends of outputs from
	// before the range, in the order of the blocks.
	data            []byte
	creates, spends []item

	// slots is a hash table of the creates. A slot holds the index of a create,
	// plus one. Zero marks a free slot, and a create that was spent keeps its
	// slot so that a second spend of it is caught.
	slots []uint32
	mask  uint64

	// sorted and buckets are for sorting.
	sorted  []item
	buckets []uint32
}

var builders = sync.Pool{New: func() any { return new(builder) }}

// free lets another build use the memory.
func (b *builder) free() {
	b.data, b.creates, b.spends = b.data[:0], b.creates[:0], b.spends[:0]
	builders.Put(b)
}

// Build returns the delta of consecutive blocks, the first of which is at
// height from. Spends of outputs created earlier in the range are matched
// here; the others are left for a merge to resolve.
//
// Build reads nothing but the blocks, so any number of ranges can be built at
// once, and in any order. It assumes that the caller has checked each block on
// its own: the merkle root, the transactions, and that the first transaction
// and only the first is a coinbase.
//
// skipCoinBase reports the heights whose coinbase creates no spendable output:
// the genesis block, and the two blocks whose coinbase was overwritten by a
// later duplicate before BIP 30. A nil function skips none.
func Build(salt Salt, from int32, blocks []*btcutil.Block,
	skipCoinBase func(int32) bool, match Matcher) (*Delta, error) {

	b := builders.Get().(*builder)
	defer b.free()
	b.salt = salt

	numOut := 0
	for _, block := range blocks {
		for _, tx := range block.MsgBlock().Transactions {
			numOut += len(tx.TxOut)
		}
	}
	size := max(16, 1<<bits.Len(uint(2*numOut)))
	b.slots = slices.Grow(b.slots[:0], size)[:size]
	clear(b.slots)
	b.mask = uint64(size - 1)

	matches := newBatch(match)
	defer matches.free()

	for i, block := range blocks {
		height := from + int32(i)
		for txIdx, tx := range block.Transactions() {
			coinBase := txIdx == 0
			if !coinBase {
				err := b.addInputs(height, uint32(txIdx), tx,
					matches)
				if err != nil {
					return nil, err
				}
			}
			if coinBase && skipCoinBase != nil && skipCoinBase(height) {
				continue
			}
			if err := b.addOutputs(height, coinBase, tx); err != nil {
				return nil, err
			}
		}
	}

	if err := matches.flush(); err != nil {
		return nil, err
	}

	return b.finish(from, from+int32(len(blocks)))
}

// find returns the slot of the create with the given outpoint, or the free
// slot where it would go.
func (b *builder) find(hash uint64, op *wire.OutPoint) uint64 {
	for slot := hash & b.mask; ; slot = (slot + 1) & b.mask {
		idx := b.slots[slot]
		if idx == 0 || b.creates[idx-1].hash == hash &&
			b.outpoint(&b.creates[idx-1]) == *op {

			return slot
		}
	}
}

// outpoint returns the outpoint of an entry.
func (b *builder) outpoint(i *item) wire.OutPoint {
	entry := b.data[i.at:]
	index, _ := uvarint32(entry, chainhash.HashSize)

	return wire.OutPoint{Hash: chainhash.Hash(entry), Index: index}
}

// added returns the item for the entry that was just added to the data after from.
func (b *builder) added(hash uint64, from int) (item, error) {
	if uint64(len(b.data)) > math.MaxUint32 {
		return item{}, errors.New("the range is too large")
	}

	return item{hash, uint32(from), uint32(len(b.data) - from)}, nil
}

func (b *builder) addInputs(height int32, txIdx uint32, tx *btcutil.Tx,
	matches *batch) error {

	for i, in := range tx.MsgTx().TxIn {
		op := &in.PreviousOutPoint
		by := Spender{height, txIdx, uint32(i)}
		hash := b.salt.key(&op.Hash, op.Index)
		idx := b.slots[b.find(hash, op)]
		if idx == 0 {
			from := len(b.data)
			b.data = appendSpend(b.data, op, &by)
			spend, err := b.added(hash, from)
			if err != nil {
				return err
			}
			b.spends = append(b.spends, spend)
			continue
		}
		c := &b.creates[idx-1]
		if c.size == 0 {
			return &OutpointError{ErrDoubleSpend, *op}
		}
		m, err := matches.next()
		if err != nil {
			return err
		}
		var create reader
		create.openMemory(b.salt, &section{b.data[c.at:][:c.size], 1})
		if err := create.coin(&m.Coin); err != nil {
			return err
		}
		m.Outpoint, m.Spender = *op, by
		c.size = 0
	}

	return nil
}

// unspendable returns whether an output is left out of the UTXO set. This is the
// rule of Bitcoin Core, so that the sets can be compared.
//
// txscript.IsUnspendable, which the rest of btcd uses, also leaves out scripts
// that don't parse. No valid chain spends such an output, so both rules accept
// the same chains.
func unspendable(pkScript []byte) bool {
	return len(pkScript) > 0 && pkScript[0] == txscript.OP_RETURN ||
		len(pkScript) > txscript.MaxScriptSize
}

func (b *builder) addOutputs(height int32, coinBase bool,
	tx *btcutil.Tx) error {

	op := wire.OutPoint{Hash: *tx.Hash()}
	for i, out := range tx.MsgTx().TxOut {
		if unspendable(out.PkScript) {
			continue
		}
		op.Index = uint32(i)
		hash := b.salt.key(&op.Hash, op.Index)
		slot := b.find(hash, &op)
		if idx := b.slots[slot]; idx != 0 && b.creates[idx-1].size != 0 {
			return &OutpointError{ErrDuplicateCreate, op}
		}
		from := len(b.data)
		b.data = appendCreate(b.data, &op, &Coin{
			Value: out.Value, Height: height, CoinBase: coinBase,
			PkScript: out.PkScript,
		})
		c, err := b.added(hash, from)
		if err != nil {
			return err
		}
		b.creates = append(b.creates, c)
		b.slots[slot] = uint32(len(b.creates))
	}

	return nil
}

// finish splits what is left into sorted shards.
func (b *builder) finish(from, to int32) (*Delta, error) {
	size := 0
	for i := range b.creates {
		size += int(b.creates[i].size)
	}
	for i := range b.spends {
		size += int(b.spends[i].size)
	}

	// All sections share one piece of memory. The creates of all shards come
	// before the spends.
	d := &Delta{from: from, to: to, salt: b.salt}
	data := make([]byte, 0, size)
	b.sort(b.creates)
	for i, rest := 0, b.sorted; i < NumShards; i++ {
		data, rest = b.cut(&d.shards[i].creates, i, data, rest)
	}
	b.sort(b.spends)
	for i := 1; i < len(b.sorted); i++ {
		// A second spend of an output from before the range was not
		// caught above, since the table only holds creates.
		if s := &b.sorted[i]; b.compare(s, &b.sorted[i-1]) == 0 {
			return nil, &OutpointError{ErrDoubleSpend, b.outpoint(s)}
		}
	}
	for i, rest := 0, b.sorted; i < NumShards; i++ {
		data, rest = b.cut(&d.shards[i].spends, i, data, rest)
	}
	d.count()

	return d, nil
}

// cut makes a section of the first entries of list, up to the end of the shard, and
// appends them to data. It also returns the rest of the list.
func (b *builder) cut(s *section, shard int, data []byte,
	list []item) ([]byte, []item) {

	start := len(data)
	for i := range list {
		e := &list[i]
		if e.hash>>(64-shardBits) != uint64(shard) {
			break
		}
		data = append(data, b.data[e.at:][:e.size]...)
		s.count++
	}
	if s.count > 0 {
		s.data = data[start:len(data):len(data)]
	}

	return data, list[s.count:]
}

// compare orders two entries by hash and then outpoint.
func (b *builder) compare(x, y *item) int {
	if x.hash != y.hash {
		return cmp.Compare(x.hash, y.hash)
	}
	p, q := b.outpoint(x), b.outpoint(y)

	return cmp.Or(
		bytes.Compare(p.Hash[:], q.Hash[:]), cmp.Compare(p.Index, q.Index),
	)
}

// perBucket is about how many entries are left to compare with each other in a sort.
const perBucket = 4

// sort puts the entries of a list that were not spent into b.sorted, in order.
//
// The hashes are spread evenly, and nobody else knows which outpoints have similar
// ones, so putting them into buckets by their first bits is most of the work.
func (b *builder) sort(list []item) {
	shift := 64 - bits.Len(uint(len(list)/perBucket))
	size := 1<<(64-shift) + 1
	b.buckets = slices.Grow(b.buckets[:0], size)[:size]
	clear(b.buckets)

	// First, a bucket has the number of entries of the one before. Then it has the
	// place of its next entry, which in the end is where the next bucket starts.
	for i := range list {
		if list[i].size != 0 {
			b.buckets[list[i].hash>>shift+1]++
		}
	}
	for i := 1; i < size; i++ {
		b.buckets[i] += b.buckets[i-1]
	}
	count := int(b.buckets[size-1])
	b.sorted = slices.Grow(b.sorted[:0], count)[:count]
	for _, e := range list {
		if e.size != 0 {
			at := &b.buckets[e.hash>>shift]
			b.sorted[*at] = e
			*at++
		}
	}
	start := uint32(0)
	for _, end := range b.buckets[:size-1] {
		// Buckets are tiny, so this is an insertion sort.
		for i := start + 1; i < end; i++ {
			for j := i; j > start; j-- {
				x, y := &b.sorted[j-1], &b.sorted[j]
				if b.compare(x, y) <= 0 {
					break
				}
				*x, *y = *y, *x
			}
		}
		start = end
	}
}
