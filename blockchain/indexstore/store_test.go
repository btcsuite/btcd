// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// testBlock is a block with its serialization, and the addresses of each of its
// transactions.
type testBlock struct {
	Block
	raw   []byte
	addrs [][]AddrHash
	locs  [][2]uint32
}

func testAddr(n uint32) AddrHash {
	return new(Salt).AddrHash(binary.LittleEndian.AppendUint32(nil, n))
}

// randomBlock makes a block whose transactions have made-up scripts. Some
// addresses are in many of them.
func randomBlock(rng *rand.Rand, height int32, maxTxs int) *testBlock {
	b := &testBlock{}
	b.Height = height
	header := wire.BlockHeader{Nonce: rng.Uint32(), Version: height}
	b.Hash = header.BlockHash()
	var raw bytes.Buffer
	_ = header.Serialize(&raw)
	n := 1 + rng.IntN(maxTxs)
	_ = wire.WriteVarInt(&raw, 0, uint64(n))
	for i := range n {
		tx := wire.NewMsgTx(int32(rng.Uint32()))
		for range 1 + rng.IntN(3) {
			in := wire.NewTxIn(&wire.OutPoint{Index: rng.Uint32()},
				make([]byte, rng.IntN(300)), nil)
			if rng.IntN(2) == 0 {
				in.Witness = wire.TxWitness{
					make([]byte, rng.IntN(300)), {},
				}
			}
			tx.AddTxIn(in)
		}
		for range 1 + rng.IntN(3) {
			tx.AddTxOut(wire.NewTxOut(1, make([]byte, rng.IntN(50))))
		}
		start := uint32(raw.Len())
		_ = tx.Serialize(&raw)
		b.Txs = append(b.Txs, Tx{tx.TxHash(), start})
		b.locs = append(b.locs, [2]uint32{
			start, uint32(raw.Len()) - start,
		})
		seen := map[AddrHash]bool{}
		var addrs []AddrHash
		for range rng.IntN(5) {
			key := testAddr(rng.Uint32N(1 << rng.UintN(12)))
			b.Addrs = append(b.Addrs, AddrRef{key, uint32(i)})
			if !seen[key] {
				addrs = append(addrs, key)
			}
			seen[key] = true
		}
		b.addrs = append(b.addrs, addrs)
	}
	b.raw = raw.Bytes()
	b.Size = uint32(len(b.raw))
	rng.Shuffle(len(b.Addrs), func(i, j int) {
		b.Addrs[i], b.Addrs[j] = b.Addrs[j], b.Addrs[i]
	})

	return b
}

// model is a chain of blocks, for comparison.
type model []*testBlock

func (m model) fetch(r Region) ([]byte, error) {
	b := m[r.Height]
	if b.Hash != r.Block {
		return nil, fmt.Errorf("block %d has another hash", r.Height)
	}
	if int(r.Off+r.Len) > len(b.raw) {
		return nil, errors.New("region beyond the end of the block")
	}

	return b.raw[r.Off : r.Off+r.Len], nil
}

// check compares a snapshot with the model.
func (m model) check(t *testing.T, rng *rand.Rand, snap *Snapshot) {
	t.Helper()
	lists := map[AddrHash][][3]uint32{}
	for h, b := range m {
		for i := range b.Txs {
			loc := [3]uint32{uint32(h), b.locs[i][0], b.locs[i][1]}
			for _, key := range b.addrs[i] {
				lists[key] = append(lists[key], loc)
			}
			if len(m) > 20 && rng.IntN(len(m)/10) > 0 {
				continue
			}
			at, raw, err := snap.Tx(&b.Txs[i].ID, m.fetch)
			got := [3]uint32{uint32(at.Height), at.Off, at.Len}
			if err != nil || got != loc || !bytes.Equal(raw,
				b.raw[loc[1]:loc[1]+loc[2]]) {

				t.Fatalf("tx %d of block %d: got %v, want %v: %v",
					i, h, got, loc, err)
			}
		}
	}
	for range 20 {
		id := chainhash.HashH(binary.LittleEndian.AppendUint64(nil,
			rng.Uint64()))
		at, raw, err := snap.Tx(&id, m.fetch)
		if raw != nil || err != nil {
			t.Fatalf("unknown transaction: %v %v", at, err)
		}
	}
	for n := range uint32(1 << 12) {
		key := testAddr(n)
		want := lists[key]
		if len(want) == 0 && rng.IntN(50) > 0 ||
			len(want) < 100 && len(m) > 20 && rng.IntN(10) > 0 {

			continue
		}
		skip := rng.IntN(len(want) + 2)
		count := rng.IntN(len(want) + 2)
		if rng.IntN(3) == 0 {
			skip, count = 0, len(want)+1
		}
		reverse := rng.IntN(2) == 0

		// Ask for the transactions of another one as well, or of the
		// same one again.
		var more []AddrHash
		if rng.IntN(3) == 0 {
			other := testAddr(rng.Uint32N(1 << rng.UintN(12)))
			if rng.IntN(5) == 0 {
				other = key
			}
			more = []AddrHash{other}
			want = union(want, lists[other])
			if rng.IntN(2) == 0 {
				skip = rng.IntN(len(want) + 2)
				count = rng.IntN(len(want) + 2)
			}
		}
		txs, skipped, err := snap.AddrTxs(
			key, skip, count, reverse, more...,
		)
		if err != nil || skipped != min(skip, len(want)) {
			t.Fatalf("address %d: skipped %d, want %d of %d: %v", n,
				skipped, skip, len(want), err)
		}
		want = slices.Clone(want)
		if reverse {
			slices.Reverse(want)
		}
		want = want[skipped:]
		want = want[:min(count, len(want))]
		if len(txs) != len(want) {
			t.Fatalf("address %d: %d of %d", n, len(txs), len(want))
		}
		for i := range txs {
			at, _, err := txs[i].Resolve(m.fetch)
			got := [3]uint32{uint32(at.Height), at.Off, at.Len}
			if err != nil || got != want[i] {
				t.Fatalf("address %d: got %v, want %v: %v", n,
					got, want[i], err)
			}
		}
	}
}

// union returns the locations that are in either list, in the order of the chain.
func union(a, b [][3]uint32) [][3]uint32 {
	all := slices.Concat(a, b)
	slices.SortFunc(all, func(x, y [3]uint32) int {
		return slices.Compare(x[:], y[:])
	})

	return slices.Compact(all)
}

func testOptions(rng *rand.Rand) Options {
	return Options{
		Policy: Policy{
			ChunkBlocks:  1 + rng.IntN(4),
			ChunkEntries: 1 + rng.IntN(200),
			ChunkMax:     4 + rng.IntN(4), KeepBlocks: rng.IntN(6),
			MaxBlocks: 12 + rng.IntN(10), MaxEntries: 1 << 20,
			Fanout: 2 + rng.IntN(3), MaxInputs: 4 + rng.IntN(20),
			Merges: 1 + rng.IntN(2),
		},
		Addrs: true, Workers: 1 + rng.IntN(3),
	}
}

func connect(s *Store, b *testBlock) error {
	p, err := s.Prepare(&b.Block)
	if err != nil {
		return err
	}

	return s.Connect(p)
}

// catchUp does what a node does after a start: it drops the blocks that aren't in
// its chain, and connects those that are missing.
func catchUp(t *testing.T, s *Store, m model) error {
	t.Helper()
	end := s.End()
	for end > 0 {
		hash, ok, err := s.BlockHash(end - 1)
		if err != nil || !ok {
			t.Fatalf("no hash for block %d: %v", end-1, err)
		}
		if int(end) <= len(m) && m[end-1].Hash == hash {
			break
		}
		end--
	}
	if err := s.Truncate(end); err != nil {
		return err
	}
	for _, b := range m[end:] {
		if err := connect(s, b); err != nil {
			return err
		}
	}

	return nil
}

// TestStoreModel does random things to a store and compares it with a model. The
// file system fails at a random step, and forgets some of what wasn't synced.
func TestStoreModel(t *testing.T) {
	runs := 300
	if testing.Short() {
		runs = 30
	}
	for seed := range runs {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			testStoreModel(t, uint64(seed))
		})
	}
}

func testStoreModel(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 1))
	opts := testOptions(rng)
	maxTxs := 1 + rng.IntN(60)
	fs := newMemFS()
	s, err := open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	var m model
	type held struct {
		snap *Snapshot
		m    model
	}
	var snaps []held
	release := func() {
		for _, h := range snaps {
			h.snap.Release()
		}
		snaps = nil
	}
	ok := func(err error) bool {
		if err == nil {
			return true
		}
		if !errors.Is(err, errCrashed) || !fs.crashed() {
			t.Fatalf("seed %d: %v", seed, err)
		}

		return false
	}
	reopen := func(crash bool) {
		release()
		err := s.Close()
		if !crash {
			ok(err)
		}
		if fs.open != 0 {
			t.Fatalf("%d files are open", fs.open)
		}
		if crash {
			fs = fs.crash(rng)
		}
		fs.crashAt = -1
		opts.Policy = testOptions(rng).Policy
		if s, err = open(fs, opts); err != nil {
			t.Fatalf("open after a crash: %v", err)
		}
		if err := catchUp(t, s, m); err != nil {
			t.Fatal(err)
		}
	}

	for range 150 {
		good := true
		switch n := rng.IntN(100); {
		case n < 70:
			b := randomBlock(rng, int32(len(m)), maxTxs)
			m = append(m[:len(m):len(m)], b)
			good = ok(connect(s, b))

		case n < 78 && len(m) > 0:
			to := len(m) - 1 - rng.IntN(min(len(m), 6))
			if rng.IntN(4) == 0 {
				to = rng.IntN(len(m))
			}
			m = m[:to:to]
			good = ok(s.Truncate(int32(to)))

		case n < 82:
			good = ok(s.Flush())

		case n < 88:
			snap, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			snaps = append(snaps, held{snap, m})

		case n < 90 && len(snaps) > 0:
			snaps[0].m.check(t, rng, snaps[0].snap)
			snaps[0].snap.Release()
			snaps = snaps[1:]

		case n < 92:
			reopen(false)

		case n < 95 && !fs.crashed():
			fs.mu.Lock()
			fs.crashAt = fs.steps + rng.IntN(40)
			fs.mu.Unlock()

		default:
			snap, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if int(s.End()) != len(m) {
				t.Fatalf("%d blocks, want %d", s.End(), len(m))
			}
			m.check(t, rng, snap)
			snap.Release()
		}
		if !good || fs.crashed() && rng.IntN(3) == 0 {
			reopen(true)
		}
	}
	reopen(fs.crashed())
	for _, h := range snaps {
		h.m.check(t, rng, h.snap)
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	m.check(t, rng, snap)
	snap.Release()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if fs.open != 0 {
		t.Fatalf("%d files are open", fs.open)
	}
}

// TestDamage changes bytes of the files. A lookup may fail then, but whatever it
// returns must be right, and it must not run forever or panic.
func TestDamage(t *testing.T) {
	rng := rand.New(rand.NewPCG(9, 9))
	fs := newMemFS()
	opts := testOptions(rng)
	s, err := open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	var m model
	for h := range 40 {
		m = append(m, randomBlock(rng, int32(h), 60))
		if err := connect(s, m[h]); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(s.Flush(), s.Close()); err != nil {
		t.Fatal(err)
	}
	lists := map[AddrHash]int{}
	for _, b := range m {
		for _, keys := range b.addrs {
			for _, key := range keys {
				lists[key]++
			}
		}
	}
	names, _ := fs.List()
	rounds, noticed, opened := 300, 0, 0
	for range rounds {
		n := fs.names[names[rng.IntN(len(names))]]
		at, bit := rng.IntN(len(n.data)), byte(1)<<rng.IntN(8)
		n.data[at] ^= bit
		s, err := open(fs, opts)
		if err != nil {
			noticed++
			n.data[at] ^= bit
			continue
		}
		opened++
		snap, err := s.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		failed := false
		for h, b := range m {
			if h >= int(s.End()) {
				break
			}
			for i := range b.Txs {
				got, raw, err := snap.Tx(&b.Txs[i].ID, m.fetch)
				if err != nil {
					failed = true
				} else if raw == nil || got.Height != int32(h) ||
					got.Off != b.locs[i][0] {

					t.Fatalf("byte %d: tx %d of block %d is "+
						"at %v", at, i, h, got)
				}
			}
		}
		for key, want := range lists {
			txs, _, err := snap.AddrTxs(key, 0, want+1, false)
			if err != nil {
				failed = true
				continue
			}
			if len(txs) != want {
				t.Fatalf("byte %d: %d of %d", at, len(txs), want)
			}
		}
		if failed {
			noticed++
		}
		snap.Release()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		n.data[at] ^= bit
	}
	t.Logf("%d of %d changes were noticed, %d after opening", noticed, rounds,
		noticed-(rounds-opened))
	if noticed < rounds {
		t.Fatal("some changes were not noticed")
	}
}
