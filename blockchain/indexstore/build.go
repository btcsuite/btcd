// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/btcsuite/btcd/chainhash/v2"
)

// Tx is a transaction of a block.
type Tx struct {
	ID chainhash.Hash

	// Start is where the transaction starts in the serialized block.
	Start uint32
}

// AddrRef says that a transaction involves an address.
type AddrRef struct {
	Addr AddrHash
	Tx   uint32
}

// Block is what the index needs to know about a block.
type Block struct {
	Height int32
	Hash   chainhash.Hash

	// Size is the length of the serialized block.
	Size uint32
	Txs  []Tx

	// Addrs may be in any order, and may have an address twice.
	Addrs []AddrRef
}

const (
	// jobBins is the binary logarithm of the number of bins that are encoded
	// at once.
	jobBins = 6

	// maxGroups keeps slots within 32 bits.
	maxGroups = 1 << (32 - groupBits)
)

var errTooManyTxs = errors.New("too many transactions in a run")

// sink takes the bytes of a run.
type sink interface{ write(b []byte) error }

type memSink struct{ b []byte }

func (m *memSink) write(b []byte) error {
	m.b = append(m.b, b...)
	return nil
}

// ordered calls work for 0 to n-1 on some goroutines, and emit with the results in
// order. At most twice as many results as workers wait for their turn.
func ordered[T any](n, workers int, work func(int) (T, error),
	emit func(T) error) error {

	if workers <= 1 || n == 1 {
		for i := range n {
			v, err := work(i)
			if err != nil {
				return err
			}
			if err := emit(v); err != nil {
				return err
			}
		}

		return nil
	}
	type result struct {
		v   T
		err error
	}
	type task struct {
		i  int
		to chan result
	}
	var (
		wg    sync.WaitGroup
		stop  = make(chan struct{})
		tasks = make(chan task)
		queue = make(chan chan result, 2*workers)
	)
	defer wg.Wait()
	defer close(stop)
	for range workers {
		wg.Go(func() {
			for t := range tasks {
				v, err := work(t.i)
				t.to <- result{v, err}
			}
		})
	}
	wg.Go(func() {
		defer close(queue)
		defer close(tasks)
		for i := range n {
			to := make(chan result, 1)
			select {
			case queue <- to:
			case <-stop:
				return
			}
			select {
			case tasks <- task{i, to}:
			case <-stop:
				return
			}
		}
	})
	for to := range queue {
		r := <-to
		if r.err != nil {
			return r.err
		}
		if err := emit(r.v); err != nil {
			return err
		}
	}

	return nil
}

// section is the encoded result of a job.
type section struct {
	data  []byte
	sizes []uint32
	n     int // entries, or addresses
	posts int
}

// jobs returns how many jobs a section is split into, as a number of bits.
func (s shape) jobs() uint { return uint(max(int(s.bin)-jobBins, 0)) }

// encodeTxs encodes the bins of a job.
func encodeTxs(s shape, width uint, job int, in []txEntry) (section, error) {
	perJob := uint(s.bin) - s.jobs()
	out := section{
		data:  make([]byte, 0, len(in)*7+1<<perJob*200),
		sizes: make([]uint32, 1<<perJob), n: len(in),
	}
	for i := range out.sizes {
		n := 0
		for n < len(in) && s.binOf(in[n].hash) == job<<perJob|i {
			n++
		}
		start := len(out.data)
		b, err := appendTxBin(out.data, s, width, in[:n])
		if err != nil {
			return out, err
		}
		out.data = b
		out.sizes[i] = uint32(len(b) - start)
		in = in[n:]
	}

	return out, nil
}

func encodeAddrs(s shape, width uint, job int, in []posting) (section, error) {
	perJob := uint(s.bin) - s.jobs()
	out := section{
		data:  make([]byte, 0, len(in)*8+1<<perJob*200),
		sizes: make([]uint32, 1<<perJob), posts: len(in),
	}
	for i := range out.sizes {
		n := 0
		for n < len(in) && s.binOf(in[n].high) == job<<perJob|i {
			n++
		}
		start := len(out.data)
		b, keys, err := appendAddrBin(out.data, s, width, in[:n])
		if err != nil {
			return out, err
		}
		if len(b)-start > 1<<32/binGroup {
			return out, errTooLarge
		}
		out.data = b
		out.sizes[i] = uint32(len(b) - start)
		out.n += keys
		in = in[n:]
	}

	return out, nil
}

// contents is what a run is made from. The functions return the sorted entries
// that belong to a job, that is, whose hashes start with some bits.
type contents struct {
	blocks []blockInfo

	// maxTxs and maxKeys are upper bounds.
	maxTxs, maxKeys uint64

	txs   func(jobBits uint, job int) ([]txEntry, error)
	addrs func(jobBits uint, job int) ([]posting, error)

	// groups and hashes pass the arrays of the same names on in pieces.
	groups, hashes func(add func([]byte) error) error
}

// writeRun encodes a run. It returns its length and where its index starts.
func writeRun(to sink, c *contents, workers int) (size, indexOff int64,
	err error) {

	var l layout
	if len(c.blocks) > 0 {
		l.groups = c.blocks[len(c.blocks)-1].end
	}
	l.tx = newShape(c.maxTxs, txBucketBits)
	l.addr = newShape(c.maxKeys, addrBucketBits)
	groupWidth, slotWidth := l.widths()
	if l.tx.prefix() > txHashBits || l.groups > maxGroups {
		return 0, 0, errTooManyTxs
	}
	put := func(b []byte) error {
		size += int64(len(b))
		return to.write(b)
	}

	txSizes := make([]uint32, 0, l.tx.bins())
	jobs := l.tx.jobs()
	err = ordered(1<<jobs, workers, func(job int) (section, error) {
		in, err := c.txs(jobs, job)
		if err != nil {
			return section{}, err
		}

		return encodeTxs(l.tx, groupWidth, job, in)
	}, func(s section) error {
		txSizes = append(txSizes, s.sizes...)
		l.txs += uint32(s.n)
		return put(s.data)
	})
	if err != nil {
		return 0, 0, err
	}
	l.txLen = size

	addrSizes := make([]uint32, 0, l.addr.bins())
	jobs = l.addr.jobs()
	err = ordered(1<<jobs, workers, func(job int) (section, error) {
		in, err := c.addrs(jobs, job)
		if err != nil {
			return section{}, err
		}

		return encodeAddrs(l.addr, slotWidth, job, in)
	}, func(s section) error {
		addrSizes = append(addrSizes, s.sizes...)
		l.keys += uint64(s.n)
		l.postings += uint64(s.posts)
		return put(s.data)
	})
	if err != nil {
		return 0, 0, err
	}
	l.addrLen = size - l.txLen

	w := newPageWriter(groupEntry, put)
	if err := c.groups(w.add); err != nil {
		return 0, 0, err
	}
	if err := w.flush(); err != nil {
		return 0, 0, err
	}
	w = newPageWriter(hashEntry, put)
	if err := c.hashes(w.add); err != nil {
		return 0, 0, err
	}
	if err := w.flush(); err != nil {
		return 0, 0, err
	}
	indexOff = size
	err = put(appendIndex(nil, &l, c.blocks, txSizes, addrSizes))

	return size, indexOff, err
}

// buildRun makes a run from one block.
func buildRun(to sink, salt *Salt, b *Block) (size, indexOff int64, err error) {
	if len(b.Txs) == 0 || b.Size >= 1<<(8*groupEntry) {
		return 0, 0, fmt.Errorf("block %d has %d transactions and %d "+
			"bytes", b.Height, len(b.Txs), b.Size)
	}
	var (
		n        = (len(b.Txs) + groupSize - 1) / groupSize
		entries  = make([]txEntry, len(b.Txs))
		postings = make([]posting, len(b.Addrs))
		groups   = make([]byte, 0, n*groupEntry)
	)
	for i := range b.Txs {
		tx := &b.Txs[i]
		entries[i] = txEntry{salt.txHash(&tx.ID), uint32(i) / groupSize}
		if i%groupSize == 0 {
			groups = append(groups, byte(tx.Start),
				byte(tx.Start>>8), byte(tx.Start>>16))
		}
	}
	for i := range b.Addrs {
		a := &b.Addrs[i]
		if int(a.Tx) >= len(b.Txs) {
			return 0, 0, fmt.Errorf("block %d has no transaction %d",
				b.Height, a.Tx)
		}
		postings[i] = posting{a.Addr, a.Tx}
	}
	slices.SortFunc(entries, compareTx)
	slices.SortFunc(postings, comparePosting)
	postings = slices.Compact(postings)

	return writeRun(to, &contents{
		blocks:  []blockInfo{{uint32(n), b.Size}},
		maxTxs:  uint64(len(entries)),
		maxKeys: uint64(len(postings)),
		txs: func(jobBits uint, job int) ([]txEntry, error) {
			return inJob(entries, jobBits, job, (*txEntry).key), nil
		},
		addrs: func(jobBits uint, job int) ([]posting, error) {
			return inJob(postings, jobBits, job, (*posting).key), nil
		},
		groups: func(add func([]byte) error) error { return add(groups) },
		hashes: func(add func([]byte) error) error { return add(b.Hash[:]) },
	}, 1)
}

// part is the beginning of a run that a merge takes.
type part struct {
	*run
	blocks int32
}

// binsFor returns the bins of a section that have the hashes of a job.
func (s shape) binsFor(jobBits uint, job int) (int, int) {
	if uint(s.bin) <= jobBits {
		bin := job >> (jobBits - uint(s.bin))
		return bin, bin + 1
	}
	more := uint(s.bin) - jobBits

	return job << more, (job + 1) << more
}

// inJob returns the part of some sorted entries that belongs to a job.
func inJob[T any](in []T, jobBits uint, job int, hash func(*T) uint64) []T {
	if jobBits == 0 {
		return in
	}
	find := func(job int) int {
		return sort.Search(len(in), func(i int) bool {
			return hash(&in[i])>>(64-jobBits) >= uint64(job)
		})
	}

	return in[find(job):find(job+1)]
}

// readBins calls f with each of the bins that have the hashes of a job.
func (r *run) readBins(s shape, t *binTable, jobBits uint, job int,
	f func(bin int, b []byte) error) error {

	from, to := s.binsFor(jobBits, job)
	off := t.at(from)
	b, err := r.src.read(off, int(t.at(to)-off), nil)
	if err != nil {
		return err
	}
	for bin := from; bin < to; bin++ {
		err := f(bin, b[t.at(bin)-off:t.at(bin+1)-off])
		if err != nil {
			return err
		}
	}

	return nil
}

// mergeInputs reads the entries of a job from all parts and sorts them.
func mergeInputs[T any](in []part, jobBits uint, job int,
	hash func(*T) uint64, compare func(a, b T) int,
	read func(p part, shift uint32, to []T) ([]T, error)) ([]T, error) {

	var (
		all   []T
		ends  []int
		shift uint32
	)
	for _, p := range in {
		got, err := read(p, shift, nil)
		if err != nil {
			return nil, err
		}
		shift += p.groupsOf(p.blocks)
		all = append(all, inJob(got, jobBits, job, hash)...)
		ends = append(ends, len(all))
	}

	return mergeSorted(all, make([]T, len(all)), ends, compare), nil
}

// mergeRuns writes a run that is the same as if it had been made from all blocks
// of the parts, which follow each other. It could have some more bins, though.
func mergeRuns(to sink, in []part, workers int) (size, indexOff int64,
	err error) {

	c := &contents{}
	groups := uint64(0)
	for _, p := range in {
		for _, b := range p.run.blocks[:p.blocks] {
			b.end += uint32(groups)
			c.blocks = append(c.blocks, b)
		}
		groups += uint64(p.groupsOf(p.blocks))
		if groups > maxGroups {
			return 0, 0, errTooManyTxs
		}
		c.maxTxs += uint64(p.txs)
		c.maxKeys += p.keys
	}
	c.txs = func(jobBits uint, job int) ([]txEntry, error) {
		return mergeInputs(in, jobBits, job,
			(*txEntry).key, compareTx,
			func(p part, shift uint32, to []txEntry) ([]txEntry,
				error) {

				width, _ := p.widths()
				limit := p.groupsOf(p.blocks)
				err := p.readBins(p.tx, &p.txBins, jobBits, job,
					func(bin int, b []byte) (err error) {
						if !p.src.checked() &&
							len(b) > 0 && !sealed(b) {

							return ErrCorrupt
						}
						to, err = readTxBin(b, p.tx, width,
							bin, limit, shift, to)

						return err
					})

				return to, err
			})
	}
	c.addrs = func(jobBits uint, job int) ([]posting, error) {
		return mergeInputs(in, jobBits, job,
			(*posting).key, comparePosting,
			func(p part, shift uint32, to []posting) ([]posting,
				error) {

				_, width := p.widths()
				limit := p.groupsOf(p.blocks) * groupSize
				err := p.readBins(p.addr, &p.addrBins, jobBits,
					job, func(bin int, b []byte) (err error) {
						to, err = readAddrBin(b, p.addr,
							width, bin, limit,
							shift*groupSize, to)

						return err
					})

				return to, err
			})
	}
	array := func(entry int, off func(part) int64, n func(part) int) func(
		func([]byte) error) error {

		return func(add func([]byte) error) error {
			for _, p := range in {
				err := p.readPaged(off(p), entry, 0, n(p), add)
				if err != nil {
					return err
				}
			}

			return nil
		}
	}
	c.groups = array(groupEntry, func(p part) int64 { return p.groupOff },
		func(p part) int { return int(p.groupsOf(p.blocks)) })
	c.hashes = array(hashEntry, func(p part) int64 { return p.hashOff },
		func(p part) int { return int(p.blocks) })

	return writeRun(to, c, workers)
}
