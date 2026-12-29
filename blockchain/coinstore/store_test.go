// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package coinstore

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain/coindelta"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// modelChain is a random chain with the set of coins after every block.
type modelChain struct {
	rng    *rand.Rand
	blocks []*Block // the first one stands for the state before all blocks
	sets   []map[wire.OutPoint]string
	next   uint64
}

func newModelChain(rng *rand.Rand) *modelChain {
	return &modelChain{
		rng: rng, blocks: []*Block{{}},
		sets: []map[wire.OutPoint]string{{}},
	}
}

func (m *modelChain) tip() int { return len(m.blocks) - 1 }

func (m *modelChain) outpoint() wire.OutPoint {
	m.next++
	var op wire.OutPoint
	binary.LittleEndian.PutUint64(op.Hash[:], m.next/3)
	op.Hash[31] = byte(m.next * 7)
	op.Index = uint32(m.next%3) * 100

	return op
}

func (m *modelChain) value() []byte {
	n := 1 + m.rng.IntN(60)
	switch m.rng.IntN(100) {
	case 0:
		n = 4000 + m.rng.IntN(100) // around the size of a page

	case 1:
		n = 10_000
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(m.rng.Uint32())
	}

	return b
}

// add appends a random block and returns it. The lookup gives the hints.
func (m *modelChain) add(t *testing.T, s *Store) *Block {
	prev := m.sets[m.tip()]
	set := maps.Clone(prev)
	b := &Block{
		Height: int32(len(m.blocks)), Prev: m.blocks[m.tip()].Hash,
	}
	binary.LittleEndian.PutUint64(b.Hash[:], m.rng.Uint64()|1)
	ops := slices.SortedFunc(maps.Keys(prev), func(a, b wire.OutPoint) int {
		return compareOutpoints(&a, &b)
	})
	m.rng.Shuffle(len(ops), func(i, j int) {
		ops[i], ops[j] = ops[j], ops[i]
	})
	ops = ops[:min(len(ops), m.rng.IntN(20))]
	coins := make([]Coin, len(ops))
	if s != nil {
		require.NoError(t, s.Fetch(ops, coins))
	}
	for i, op := range ops {
		if s != nil {
			require.True(t, coins[i].Found)
			require.Equal(t, prev[op], string(coins[i].Value))
		}
		b.Spends = append(b.Spends, Spend{op, coins[i].Loc})
		delete(set, op)

		// Now and then a coin is overwritten.
		if m.rng.IntN(20) == 0 {
			v := m.value()
			b.Creates = append(b.Creates, Create{op, v})
			set[op] = string(v)
		}
	}
	for range m.rng.IntN(25) {
		op, v := m.outpoint(), m.value()
		b.Creates = append(b.Creates, Create{op, v})
		set[op] = string(v)
	}
	m.blocks, m.sets = append(m.blocks, b), append(m.sets, set)

	return b
}

// undo returns the inverse of the newest block.
func (m *modelChain) undo() *Block {
	b, before := m.blocks[m.tip()], m.sets[m.tip()-1]
	u := &Block{Height: b.Height, Hash: b.Hash, Prev: b.Prev}
	for _, c := range b.Creates {
		u.Spends = append(u.Spends, Spend{Outpoint: c.Outpoint})
	}
	for _, s := range b.Spends {
		u.Creates = append(u.Creates, Create{
			s.Outpoint, []byte(before[s.Outpoint]),
		})
	}

	return u
}

// again puts a block back that was removed.
func (m *modelChain) again(b *Block) {
	set := maps.Clone(m.sets[m.tip()])
	for _, s := range b.Spends {
		delete(set, s.Outpoint)
	}
	for _, c := range b.Creates {
		set[c.Outpoint] = string(c.Value)
	}
	m.blocks, m.sets = append(m.blocks, b), append(m.sets, set)
}

func (m *modelChain) pop() {
	m.blocks, m.sets = m.blocks[:m.tip()], m.sets[:m.tip()]
}

// changes returns what the blocks after from do to the coins together, in the
// form that Apply asks for it.
func (m *modelChain) changes(from int,
	salt coindelta.Salt) func(int) ([]wire.OutPoint, []Create, error) {

	spent := make(map[wire.OutPoint]bool)
	for _, b := range m.blocks[from+1:] {
		for _, s := range b.Spends {
			spent[s.Outpoint] = true
		}
	}
	old, new := m.sets[from], m.sets[m.tip()]

	return func(shard int) ([]wire.OutPoint, []Create, error) {
		var (
			spends  []wire.OutPoint
			creates []Create
		)
		for op := range spent {
			if _, ok := old[op]; ok && shardOf(salt.Hash(&op)) == shard {
				spends = append(spends, op)
			}
		}
		for op, v := range new {
			if _, ok := old[op]; ok && !spent[op] {
				continue
			}
			if shardOf(salt.Hash(&op)) == shard {
				creates = append(creates, Create{op, []byte(v)})
			}
		}

		return spends, creates, nil
	}
}

// check compares a snapshot with the model, by lookups and as a whole.
func (m *modelChain) check(t *testing.T, s *Snapshot, height int) {
	set := m.sets[height]
	got, hash := s.Tip()
	require.EqualValues(t, height, got)
	require.Equal(t, m.blocks[height].Hash, hash)

	var ops []wire.OutPoint
	for _, other := range m.sets[max(0, height-30):] {
		for op := range other {
			ops = append(ops, op)
		}
	}
	coins := make([]Coin, len(ops))
	require.NoError(t, s.Fetch(ops, coins))
	for i, op := range ops {
		want, ok := set[op]
		require.Equal(t, ok, coins[i].Found, "%v", op)
		require.Equal(t, want, string(coins[i].Value))
	}

	var mu sync.Mutex
	all := map[wire.OutPoint]string{}
	require.NoError(t, s.ForEach(func(op *wire.OutPoint, v []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if _, ok := all[*op]; ok {
			return fmt.Errorf("%v twice", op)
		}
		all[*op] = string(v)

		return nil
	}))
	require.True(t, maps.Equal(set, all))
}

func testOptions(rng *rand.Rand) Options {
	return Options{
		Policy: Policy{
			ChunkBlocks: 1 + rng.IntN(4), ChunkBytes: rng.IntN(5000),
			ChunkMax: 4 + rng.IntN(4), KeepBlocks: rng.IntN(5),
			MaxBlocks: 12 + rng.IntN(5), Fanout: 2 + rng.IntN(3),
			MaxDead: 20 + rng.IntN(60), MaxSpent: rng.IntN(2000),
		},
		Readers: 1 + rng.IntN(4), Workers: 1 + rng.IntN(3),
	}
}

func newTestStore(t *testing.T, fs fileSystem, opts Options) *Store {
	l, err := newLoader(fs)
	require.NoError(t, err)
	require.NoError(t, l.Finish(0, chainhash.Hash{}))
	s, err := open(fs, opts)
	require.NoError(t, err)

	return s
}

// TestStoreModel runs random operations against the model, with crashes at random
// steps of the file system.
func TestStoreModel(t *testing.T) {
	t.Parallel()
	seeds := 400
	if testing.Short() {
		seeds = 60
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			testStoreModel(t, uint64(seed))
		})
	}
}

func testStoreModel(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 1))
	fs := newMemFS()
	m := newModelChain(rng)
	s := newTestStore(t, fs, testOptions(rng))

	type held struct {
		snap *Snapshot
		m    modelChain
	}
	var snaps []held
	release := func(i int) {
		snaps[i].snap.Release()
		snaps = slices.Delete(snaps, i, i+1)
	}

	// restart opens the store from what a crash has left, and connects the
	// blocks that are gone from memory.
	restart := func() {
		for len(snaps) > 0 {
			release(0)
		}
		_ = s.Close()
		fs = fs.crash(rng)
		var err error
		s, err = open(fs, testOptions(rng))
		require.NoError(t, err)

		// A block that Undo has removed may still be there, or not.
		height, hash := s.Buried()
		if int(height) == m.tip()+1 {
			t.Fatal("undone block came back")
		}
		require.LessOrEqual(t, int(height), m.tip())
		require.Equal(t, m.blocks[height].Hash, hash)
		for _, b := range m.blocks[height+1:] {
			require.NoError(t, s.Connect(b))
		}
	}
	crashed := func(err error) bool {
		if err == nil {
			return false
		}
		require.ErrorIs(t, err, errCrashed)
		restart()

		return true
	}

	for range 250 {
		switch op := rng.IntN(100); {
		case op < 5:
			// Several blocks at once, which are never in memory.
			from := m.tip()
			for range 1 + rng.IntN(8) {
				m.add(t, nil)
			}
			last := m.blocks[m.tip()]
			err := s.Apply(last.Height, last.Hash, m.changes(
				from, s.Salt(),
			))
			if !crashed(err) {
				h, _ := s.Buried()
				require.Equal(t, last.Height, h)
			}

		case op < 60:
			// The model looks up coins, which a crash doesn't stop.
			b := m.add(t, s)
			if err := s.Connect(b); err != nil {
				crashed(err)
			}

		case op < 75:
			for range 1 + rng.IntN(6) {
				if m.tip() == 0 {
					break
				}
				err := s.Disconnect()
				if errors.Is(err, ErrBuried) {
					u := m.undo()
					err = s.Undo(u)
					if err != nil {
						// The undo may have become
						// durable all the same.
						require.ErrorIs(t, err, errCrashed)
						_ = s.Close()
						fs = fs.crash(rng)
						s, err = open(fs, testOptions(rng))
						require.NoError(t, err)
						h, _ := s.Buried()
						for len(snaps) > 0 {
							release(0)
						}
						if int(h) == m.tip() {
							require.NoError(t, s.Undo(u))
						}
						m.pop()
						break
					}
				}
				if crashed(err) {
					break
				}
				m.pop()
			}

		case op < 77:
			// The same blocks go and come back, with the locations
			// that their coins had before.
			var (
				back []*Block
				down bool
			)
			for range 1 + rng.IntN(20) {
				if m.tip() == 0 {
					break
				}
				err := s.Disconnect()
				if errors.Is(err, ErrBuried) {
					err = s.Undo(m.undo())
				}
				if err != nil {
					require.ErrorIs(t, err, errCrashed)
					down = true
					break
				}
				back = append(back, m.blocks[m.tip()])
				m.pop()
			}
			for _, b := range slices.Backward(back) {
				m.again(b)
			}
			if down {
				restart()
				break
			}
			for _, b := range slices.Backward(back) {
				if crashed(s.Connect(b)) {
					break
				}
			}

		case op < 80:
			crashed(s.Flush())

		case op < 88:
			snap, err := s.Snapshot()
			require.NoError(t, err)
			snaps = append(snaps, held{snap, modelChain{
				blocks: slices.Clone(m.blocks),
				sets:   slices.Clone(m.sets),
			}})

		case op < 94 && len(snaps) > 0:
			i := rng.IntN(len(snaps))
			h := &snaps[i]
			h.m.check(t, h.snap, h.m.tip())
			release(i)

		case op < 96:
			crashed(s.Settle())

		case op < 99:
			fs.mu.Lock()
			fs.crashAt = fs.steps + rng.IntN(40)
			fs.mu.Unlock()

		default:
			restart()
		}
	}
	for len(snaps) > 0 {
		release(0)
	}
	snap, err := s.Snapshot()
	require.NoError(t, err)
	m.check(t, snap, m.tip())
	snap.Release()
	if !crashed(s.Flush()) && !crashed(s.Settle()) {
		// Files that aren't needed are gone.
		files := map[string]bool{manifestName: true}
		s.base.each(func(r *runRef) { files[r.file.name] = true })
		for _, id := range s.spentFiles {
			files[spentName(id)] = true
		}
		require.NoError(t, s.Close())
		names, err := fs.List()
		require.NoError(t, err)

		// Files can stay if there was a crash as they were removed. The
		// next Open removes them.
		if fs.crashed() {
			require.Subset(t, names, slices.Collect(maps.Keys(files)))
		} else {
			require.ElementsMatch(t,
				slices.Collect(maps.Keys(files)), names)
		}
	}
	require.NoError(t, ignoreCrash(s.Close()))
	require.Zero(t, fs.open)
}

func ignoreCrash(err error) error {
	if errors.Is(err, errCrashed) {
		return nil
	}

	return err
}

// TestCore runs random events and checks what the Core asks for.
func TestCore(t *testing.T) {
	t.Parallel()
	for seed := range uint64(500) {
		rng := rand.New(rand.NewPCG(seed, 2))
		c := NewCore(testOptions(rng).Policy, 1)
		var (
			chunks  []int
			burying bool
			bytes   []int
		)
		step := func(e Event) {
			for _, effect := range c.Step(e) {
				switch effect := effect.(type) {
				case PushEffect:
					if effect.NewChunk {
						chunks = append(chunks, 0)
					}
					last := len(chunks) - 1
					require.False(t, last == 0 && burying,
						"block for a chunk being buried")
					chunks[last]++

				case PopEffect:
					last := len(chunks) - 1
					require.False(t, last == 0 && burying)
					if chunks[last]--; chunks[last] == 0 {
						chunks = chunks[:last]
					}

				case BuryEffect:
					require.False(t, burying)
					require.NotEmpty(t, chunks)
					burying = true
				}
			}
			n := 0
			for _, k := range chunks {
				require.Positive(t, k)
				n += k
			}
			require.Equal(t, n, c.Blocks())
		}
		for range 300 {
			switch op := rng.IntN(10); {
			case op < 5 && !c.Full():
				bytes = append(bytes, rng.IntN(3000))
				step(Connected{bytes[len(bytes)-1]})
			case op < 7 && len(bytes) > 0 && c.CanPop():
				last := len(bytes) - 1
				step(Disconnected{bytes[last]})
				bytes = bytes[:last]
			case op == 7:
				step(Drain{})
			case burying:
				burying = false
				bytes = bytes[chunks[0]:]
				chunks = chunks[1:]
				step(Buried{})
			}
		}

		// After a drain everything gets buried.
		step(Drain{})
		for burying {
			burying = false
			chunks = chunks[1:]
			step(Buried{})
		}
		require.Zero(t, c.Blocks())
	}
}

// TestStoreFiles uses real files, and readers beside the writer.
func TestStoreFiles(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(7, 7))
	dir := t.TempDir()
	opts := testOptions(rng)
	s, err := New(dir, chainhash.Hash{}, opts)
	require.NoError(t, err)
	_, err = New(dir, chainhash.Hash{}, opts)
	require.ErrorIs(t, err, ErrExists)

	m := newModelChain(rng)
	var (
		wg   sync.WaitGroup
		stop = make(chan struct{})
	)
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				snap, err := s.Snapshot()
				if err != nil {
					t.Error(err)
					return
				}

				// Lookups and a scan must agree.
				var mu sync.Mutex
				all := map[wire.OutPoint]string{}
				err = snap.ForEach(func(op *wire.OutPoint,
					v []byte) error {

					mu.Lock()
					defer mu.Unlock()
					all[*op] = string(v)

					return nil
				})
				ops := slices.Collect(maps.Keys(all))
				coins := make([]Coin, len(ops))
				err = errors.Join(err, snap.Fetch(ops, coins))
				for i, op := range ops {
					if string(coins[i].Value) != all[op] {
						err = errors.Join(err,
							fmt.Errorf("%v differs", op))
					}
				}
				if err != nil {
					t.Error(err)
				}
				snap.Release()
			}
		})
	}
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				if err := s.Flush(); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	for range 400 {
		require.NoError(t, s.Connect(m.add(t, s)))
	}
	close(stop)
	wg.Wait()
	require.NoError(t, s.Settle())
	require.Positive(t, s.Stats().Merges)
	require.NoError(t, s.Close())

	s, err = Open(dir, opts)
	require.NoError(t, err)
	height, _ := s.Buried()
	require.Positive(t, height)
	for _, b := range m.blocks[height+1:] {
		require.NoError(t, s.Connect(b))
	}
	snap, err := s.Snapshot()
	require.NoError(t, err)
	m.check(t, snap, m.tip())
	snap.Release()
	require.NoError(t, s.Close())
}

// TestCorrupt changes one byte of a store. That must be noticed, unless nothing
// depends on the byte.
func TestCorrupt(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(3, 3))
	fs := newMemFS()
	opts := testOptions(rng)
	s := newTestStore(t, fs, opts)
	m := newModelChain(rng)
	for range 60 {
		require.NoError(t, s.Connect(m.add(t, s)))
	}
	require.NoError(t, s.Flush())
	require.NoError(t, s.Settle())
	require.NoError(t, s.Close())

	noticed := 0
	const tries = 2000
	for range tries {
		bad := fs.crash(rng)
		names, err := bad.List()
		require.NoError(t, err)
		n := bad.names[names[rng.IntN(len(names))]]
		n.data[rng.IntN(len(n.data))] ^= 1 << rng.IntN(8)

		s, err := open(bad, opts)
		if err != nil {
			require.ErrorIs(t, err, ErrCorrupt)
			noticed++
			continue
		}
		snap, err := s.Snapshot()
		require.NoError(t, err)
		var mu sync.Mutex
		all := map[wire.OutPoint]string{}
		err = snap.ForEach(func(op *wire.OutPoint, v []byte) error {
			mu.Lock()
			defer mu.Unlock()
			all[*op] = string(v)

			return nil
		})
		if err != nil {
			require.ErrorIs(t, err, ErrCorrupt)
			noticed++
		} else {
			require.True(t, maps.Equal(m.sets[m.tip()], all))
		}
		snap.Release()
		_ = s.Close()
	}
	// Many bytes are padding, which nothing reads.
	require.Greater(t, noticed, tries/10)
}

// TestRankIndex checks that a coin's position is always among those that the
// index returns, and that few others are.
func TestRankIndex(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(5, 5))
	for _, n := range []int{1, 2, 63, 64, 65, 1000, 100_000} {
		hashes := make([]uint64, n)
		for i := range hashes {
			hashes[i] = rng.Uint64() >> shardBits
		}

		// Some hashes are equal, and some share a bucket.
		for i := 0; i+3 < n; i += 50 {
			hashes[i+1] = hashes[i]
			hashes[i+2] = hashes[i] + 1
		}
		slices.Sort(hashes)
		b := newIndexBuilder(uint32(n))
		for _, h := range hashes {
			require.NoError(t, b.add(h))
		}
		built, err := b.finish()
		require.NoError(t, err)
		raw := built.append(nil)
		require.Len(t, raw, built.size())
		idx, rest, err := decodeIndex(append(raw, 1), uint32(n))
		require.NoError(t, err)
		require.Len(t, rest, 1)
		for i, h := range hashes {
			from, to := idx.find(h)
			require.LessOrEqual(t, from, uint32(i))
			require.Greater(t, to, uint32(i))
		}
		false_ := 0
		for range 100_000 {
			from, to := idx.find(rng.Uint64() >> shardBits)
			false_ += int(to - from)
		}
		if n >= 1000 {
			require.Less(t, false_, 100_000/200)
		}
	}
	b := newIndexBuilder(2)
	require.NoError(t, b.add(5))
	require.ErrorIs(t, b.add(4), errOrder)
	_, err := b.finish()
	require.Error(t, err)
}

// TestCarry compares carry with a search for every coin.
func TestCarry(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(9, 9))
	for range 2000 {
		type coin struct {
			run uint8
			pos uint32
		}
		var (
			before, now []bitmap
			out         []coin
		)
		for r := range 1 + rng.IntN(4) {
			n := uint32(1 + rng.IntN(200))
			b := newBitmap(n)
			for range rng.IntN(100) {
				b.set(uint32(rng.IntN(int(n))))
			}
			a := slices.Clone(b)
			for range rng.IntN(20) {
				a.set(uint32(rng.IntN(int(n))))
			}
			before, now = append(before, b), append(now, a)
			for p := range n {
				if !b.has(p) {
					out = append(out, coin{uint8(r), p})
				}
			}
		}

		// A random merge that keeps the order within each run.
		order := make([]int, len(out))
		for i := range order {
			order[i] = i
		}
		rng.Shuffle(len(order), func(i, j int) {
			order[i], order[j] = order[j], order[i]
		})
		queues := map[uint8][]coin{}
		for _, c := range out {
			queues[c.run] = append(queues[c.run], c)
		}
		var (
			origin []uint8
			want   []uint32
		)
		for _, i := range order {
			r := out[i].run
			c := queues[r][0]
			queues[r] = queues[r][1:]
			if now[r].has(c.pos) {
				want = append(want, uint32(len(origin)))
			}
			origin = append(origin, r)
		}
		require.True(t, slices.Equal(want, carry(origin, before, now)))
	}
}

// TestSpine compares the list with a slice, and checks its shape.
func TestSpine(t *testing.T) {
	t.Parallel()
	var (
		s      *spine
		blocks []*memBlock
		rng    = rand.New(rand.NewPCG(2, 2))
	)
	for i := range 2000 {
		if len(blocks) < maxChunk && (len(blocks) == 0 ||
			rng.IntN(100) < 55) {

			b := &memBlock{height: int32(i)}
			s, blocks = s.push(b), append(blocks, b)
		} else {
			s, blocks = s.pop(), blocks[:len(blocks)-1]
		}
		got := chunk{spine: s}.all()
		require.True(t, slices.Equal(blocks, got))
		spans := 0
		for at := s; at != nil; at = at.tail {
			spans++
		}
		require.LessOrEqual(t, spans, 8)
	}
}

// TestLoader loads coins in random order, with some of the parts in files.
func TestLoader(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(4, 4))
	fs := newMemFS()
	l, err := newLoader(fs)
	require.NoError(t, err)
	want := map[wire.OutPoint]string{}
	value := make([]byte, 9000)
	m := newModelChain(rng)
	for i := range 12_000 {
		op := m.outpoint()
		binary.LittleEndian.PutUint64(value, uint64(i))
		v := value[:8+rng.IntN(len(value)-8)]
		want[op] = string(v)
		require.NoError(t, l.Add(&op, v))
	}
	spilled := slices.ContainsFunc(l.parts[:], func(p part) bool {
		return p.f != nil
	})
	require.True(t, spilled)
	require.NoError(t, l.Finish(77, chainhash.Hash{7}))
	s, err := open(fs, testOptions(rng))
	require.NoError(t, err)
	snap, err := s.Snapshot()
	require.NoError(t, err)
	m.blocks, m.sets = make([]*Block, 78), make([]map[wire.OutPoint]string, 78)
	m.blocks[77], m.sets[77] = &Block{Hash: chainhash.Hash{7}}, want
	m.check(t, snap, 77)
	snap.Release()
	require.NoError(t, s.Close())

	l, err = newLoader(newMemFS())
	require.NoError(t, err)
	op := m.outpoint()
	require.NoError(t, l.Add(&op, []byte{1}))
	require.NoError(t, l.Add(&op, []byte{2}))
	require.Error(t, l.Finish(1, chainhash.Hash{}))
}

// TestStoreErrors checks that mistakes of the caller are refused.
func TestStoreErrors(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(1, 1))
	fs := newMemFS()
	s := newTestStore(t, fs, testOptions(rng))
	op := wire.OutPoint{Index: 3}
	require.ErrorIs(t, s.Connect(&Block{Height: 2}), ErrOrder)
	require.ErrorIs(t, s.Disconnect(), ErrBuried)
	require.ErrorIs(t, s.Undo(&Block{Height: 1}), ErrOrder)
	require.NoError(t, s.Connect(&Block{
		Height: 1, Spends: []Spend{{Outpoint: op}},
	}))
	require.ErrorIs(t, s.Flush(), ErrMissingCoin)
	require.ErrorIs(t, s.Connect(&Block{Height: 2}), ErrMissingCoin)
	require.ErrorIs(t, s.Close(), ErrMissingCoin)
	_, err := s.Snapshot()
	require.ErrorIs(t, err, ErrClosed)

	fs.names[manifestName].data[9] ^= 1
	_, err = open(fs, testOptions(rng))
	require.ErrorIs(t, err, ErrCorrupt)
	require.False(t, bytes.Equal(nil, fs.names[manifestName].data))
}

// TestBuild makes a store from sorted coins, and from ones that aren't.
func TestBuild(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(5, 5))
	m := newModelChain(rng)
	salt := coindelta.Salt{3, 4}
	want := map[wire.OutPoint]string{}
	var shards [NumShards][]wire.OutPoint
	for range 20_000 {
		op := m.outpoint()
		shard := shardOf(salt.Hash(&op))
		if _, ok := want[op]; ok || shard == 6 {
			// One shard stays empty.
			continue
		}
		want[op] = string(m.value())
		shards[shard] = append(shards[shard], op)
	}
	for _, ops := range shards {
		slices.SortFunc(ops, func(a, b wire.OutPoint) int {
			return cmp.Or(cmp.Compare(salt.Hash(&a), salt.Hash(&b)),
				compareOutpoints(&a, &b))
		})
	}
	coins := func(shard int, add func(*wire.OutPoint, []byte) error) error {
		for _, op := range shards[shard] {
			if err := add(&op, []byte(want[op])); err != nil {
				return err
			}
		}
		return nil
	}
	fs := newMemFS()
	hash := chainhash.Hash{7}
	require.NoError(t, build(fs, salt, 77, hash, 3, coins))
	s, err := open(fs, testOptions(rng))
	require.NoError(t, err)
	snap, err := s.Snapshot()
	require.NoError(t, err)
	m.blocks, m.sets = make([]*Block, 78), make([]map[wire.OutPoint]string, 78)
	m.blocks[77], m.sets[77] = &Block{Hash: hash}, want
	m.check(t, snap, 77)
	snap.Release()
	require.NoError(t, s.Close())

	bad := errors.New("bad")
	swap := func(i, j int) { shards[2][i], shards[2][j] = shards[2][j], shards[2][i] }
	for _, test := range []struct {
		err   error
		coins func(int, func(*wire.OutPoint, []byte) error) error
	}{
		{bad, func(shard int, _ func(*wire.OutPoint, []byte) error) error {
			if shard == 9 {
				return bad
			}
			return nil
		}},
		{errOrder, func(shard int,
			add func(*wire.OutPoint, []byte) error) error {

			swap(5, 6)
			defer swap(5, 6)
			return coins(2, add)
		}},
	} {
		fs := newMemFS()
		err := build(fs, salt, 77, hash, 1, func(shard int,
			add func(*wire.OutPoint, []byte) error) error {

			if shard != 2 && test.err == errOrder {
				return nil
			}
			return test.coins(shard, add)
		})
		require.ErrorIs(t, err, test.err)
		names, err := fs.List()
		require.NoError(t, err)
		require.Empty(t, names)
	}
}

// TestBeforeBury checks that nothing goes to disk when the callback fails.
func TestBeforeBury(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "coins")
	require.NoError(t, Remove(dir))
	full := errors.New("full")
	calls := 0
	opts := DefaultOptions()
	s, err := New(dir, chainhash.Hash{}, opts)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	opts.BeforeBury = func() error {
		if calls++; calls > 1 {
			return full
		}
		return nil
	}
	s, err = Open(dir, opts)
	require.NoError(t, err)
	require.NoError(t, s.Connect(&Block{Height: 1, Hash: chainhash.Hash{1}}))
	require.NoError(t, s.Flush())
	require.Equal(t, 1, calls)
	require.NoError(t, s.Connect(&Block{
		Height: 2, Hash: chainhash.Hash{2}, Prev: chainhash.Hash{1},
	}))
	require.ErrorIs(t, s.Flush(), full)
	_ = s.Close()
	s, err = Open(dir, DefaultOptions())
	require.NoError(t, err)
	height, _ := s.Tip()
	require.EqualValues(t, 1, height)
	require.NoError(t, s.Close())

	require.NoError(t, Remove(dir))
	_, err = Open(dir, opts)
	require.ErrorIs(t, err, os.ErrNotExist)
	names, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, names)
	s, err = New(dir, chainhash.Hash{}, opts)
	require.NoError(t, err)
	require.NoError(t, s.Close())
}

// TestApplyRefuses checks that Apply changes nothing if what it is given can't
// be right.
func TestApplyRefuses(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 7))
	s := newTestStore(t, newMemFS(), testOptions(rng))
	defer func() { require.NoError(t, s.Close()) }()

	var op wire.OutPoint
	op.Hash[0] = 1
	shard := shardOf(s.Salt().Hash(&op))
	only := func(at int, spends []wire.OutPoint,
		creates []Create) func(int) ([]wire.OutPoint, []Create, error) {

		return func(i int) ([]wire.OutPoint, []Create, error) {
			if i != at {
				return nil, nil, nil
			}
			return spends, creates, nil
		}
	}
	coin := Create{op, []byte("coin")}
	hash := chainhash.Hash{1}

	require.ErrorIs(t, s.Apply(1, hash, only(
		shard, []wire.OutPoint{op}, nil,
	)), ErrMissingCoin)
	require.ErrorIs(t, s.Apply(1, hash, only(
		(shard+1)%NumShards, nil, []Create{coin},
	)), ErrShard)
	require.ErrorIs(t, s.Apply(1, hash, only(
		shard, nil, []Create{coin, coin},
	)), ErrShard)
	require.ErrorIs(t, s.Apply(0, hash, only(shard, nil, nil)), ErrOrder)

	height, _ := s.Buried()
	require.Zero(t, height)
	require.NoError(t, s.Apply(5, hash, only(shard, nil, []Create{coin})))
	coins := make([]Coin, 1)
	require.NoError(t, s.Fetch([]wire.OutPoint{op}, coins))
	require.True(t, coins[0].Found)

	require.ErrorIs(t, s.Apply(6, chainhash.Hash{2}, only(
		shard, []wire.OutPoint{op, op}, nil,
	)), ErrShard)
}
