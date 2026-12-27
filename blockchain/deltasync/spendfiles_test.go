// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package deltasync

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// openSpending opens a node with or without the option SpendFiles.
func openSpending(t *testing.T, path string, files bool) *node {
	n := openNode(t, path)
	n.spendFiles = files
	n.load(t, n.db)

	return n
}

// kill returns the node that finds what is on disk now, without anything that is only
// in memory.
func (n *node) kill(t *testing.T, files bool) *node {
	path := filepath.Join(t.TempDir(), "db")
	require.Eventually(t, func() bool {
		// Leveldb may delete a table while it is copied.
		require.NoError(t, os.RemoveAll(path))
		return os.CopyFS(path, os.DirFS(n.path)) == nil
	}, time.Minute, time.Millisecond)
	require.NoError(t, n.db.Close())

	return openSpending(t, path, files)
}

// inFiles returns the numbers of spend journal entries in files, and of the others that
// aren't empty.
func (n *node) inFiles(t *testing.T) (files, rows int) {
	require.NoError(t, n.db.View(func(tx database.Tx) error {
		count := func(name string, count *int) error {
			b := tx.Metadata().Bucket([]byte(name))
			if b == nil {
				return nil
			}

			return b.ForEach(func(_, v []byte) error {
				if len(v) > 0 {
					*count++
				}

				return nil
			})
		}
		if err := count("spendjournalfiles", &files); err != nil {
			return err
		}

		return count("spendjournal", &rows)
	}))

	return files, rows
}

// requireSpent checks the spend journal of all blocks of a chain.
func requireSpent(t *testing.T, want, got *node, blocks []*wire.MsgBlock) {
	t.Helper()
	for i, b := range blocks {
		block := btcutil.NewBlock(b)
		a, err := want.FetchSpendJournal(block)
		require.NoError(t, err)
		b, err := got.FetchSpendJournal(block)
		require.NoError(t, err)
		require.Equal(t, a, b, "height %d", i+1)
	}
}

// requireSameState checks that two nodes have the same best chain with the same coins
// and spend journal. A node that was killed may have lost blocks that aren't in it.
func requireSameState(t *testing.T, want, got *node) {
	t.Helper()
	require.Equal(t, want.BestSnapshot(), got.BestSnapshot())
	state := func(n *node) map[string]string {
		rows := n.dump(t)
		for row := range rows {
			if !strings.HasPrefix(row, "/utxoset") &&
				!strings.HasPrefix(row, "/spendjournal/") &&
				!strings.HasPrefix(row, "/heightidx/") {

				delete(rows, row)
			}
		}
		require.Greater(t, len(rows), int(n.BestSnapshot().Height))

		return rows
	}
	require.Equal(t, state(want), state(got))
}

// TestSpendFiles compares a node that is killed, restarted and has the option changed
// at random, while its chain is reorganized several times, with one that has everything
// in the database.
func TestSpendFiles(t *testing.T) {
	for seed := range uint64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			testSpendFiles(t, rand.New(rand.NewPCG(seed, 41)))
		})
	}
}

func testSpendFiles(t *testing.T, rng *rand.Rand) {
	want := openNode(t, filepath.Join(t.TempDir(), "want"))
	got := openSpending(t, filepath.Join(t.TempDir(), "got"), true)
	b := (&branch{rng: rng}).mine(130)
	for range 6 {
		want.process(t, b.blocks)
		for done := 0; done < len(b.blocks); {
			switch rng.IntN(5) {
			case 0:
				got = got.kill(t, rng.IntN(2) == 0)

				// The last blocks may be gone.
				done = 0
			case 1:
				require.NoError(t, got.FlushUtxoCache(
					blockchain.FlushRequired))
				require.NoError(t, got.db.(database.Flusher).Flush())
			case 2:
				require.NoError(t, got.FlushUtxoCache(
					blockchain.FlushRequired))
				require.NoError(t, got.db.Close())
				got = openSpending(t, got.path, rng.IntN(2) == 0)
			}
			done = min(done+1+rng.IntN(60), len(b.blocks))
			got.process(t, b.blocks[:done])
		}
		requireSameState(t, want, got)
		requireSpent(t, want, got, b.blocks)

		// The next branch is longer, and starts some blocks back.
		back := 1 + rng.IntN(25)
		b = b.fork(len(b.blocks) - back).mine(back + 1 + rng.IntN(10))
	}
	files, _ := got.inFiles(t)
	require.NotZero(t, files)

	// Without any entry, no block could be disconnected.
	hash, err := want.BlockHashByHeight(1)
	require.NoError(t, err)
	for _, n := range []*node{want, got} {
		require.NoError(t, n.InvalidateBlock(hash))
	}
	requireSameState(t, want, got)
	files, rows := got.inFiles(t)
	require.Zero(t, files+rows)
}

// TestHandoffSpendFiles checks that the entries that a handoff has put into files are
// those of a node that has connected every block, also after a crash and if the option
// was changed then.
func TestHandoffSpendFiles(t *testing.T) {
	const tip, many = 300, 1 << 30
	main := (&branch{rng: rand.New(rand.NewPCG(42, 43))}).mine(tip)
	fork := main.fork(tip - 40).mine(45)
	for _, before := range []bool{false, true} {
		for _, crash := range []int{many, 3, 12, -1} {
			name := fmt.Sprintf("files %v, crash %d", before, crash)
			t.Run(name, func(t *testing.T) {
				want := openNode(t, filepath.Join(t.TempDir(), "want"))
				want.process(t, main.blocks)
				dir := t.TempDir()
				n := openNode(t, filepath.Join(dir, "db"))
				n.spendFiles = before
				db := &crashingDB{DB: n.db, left: many}
				n.load(t, db)
				db.left = crash
				err := handOver(t, n, main.blocks, dir)
				if crash != many {
					require.ErrorIs(t, err, errCrash)
					require.NoError(t, n.db.Close())
					n = openSpending(t, n.path, !before)
					err = handOver(t, n, main.blocks, dir)
				}
				require.NoError(t, err)
				require.NoError(t, n.db.Close())

				// The option doesn't matter for reading.
				got := openNode(t, n.path)
				files, rows := got.inFiles(t)
				if crash == many {
					require.Equal(t, before, files > 0)
					require.Equal(t, before, rows == 0)
				}
				requireSpent(t, want, got, main.blocks)
				for _, n := range []*node{want, got} {
					n.process(t, fork.blocks)
				}
				requireSpent(t, want, got, fork.blocks)
				hash := main.blocks[0].BlockHash()
				for _, n := range []*node{want, got} {
					require.NoError(t, n.InvalidateBlock(&hash))
				}
				files, rows = got.inFiles(t)
				require.LessOrEqual(t, files+rows, tip)
				require.Equal(t, want.BestSnapshot(), got.BestSnapshot())
			})
		}
	}
}

// TestSpendFilesDefault checks that a database made with SpendFilesForNew keeps the
// spend journal in files without any option, that no other database does, and that
// NoSpendFiles has the last word.
func TestSpendFilesDefault(t *testing.T) {
	main := (&branch{rng: rand.New(rand.NewPCG(44, 45))}).mine(200)
	open := func(path string, config blockchain.Config) *node {
		params := chaincfg.RegressionNetParams
		db, err := database.Open("ffldb", path, params.Net)
		if err != nil {
			db, err = database.Create("ffldb", path, params.Net)
		}
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		config.DB, config.ChainParams = db, &params
		config.TimeSource = blockchain.NewMedianTime()
		chain, err := blockchain.New(&config)
		require.NoError(t, err)

		return &node{BlockChain: chain, db: db, path: path}
	}

	// connect connects the blocks up to a height, and returns how many more
	// entries are in files.
	var done int
	connect := func(n *node, height int) int {
		before, _ := n.inFiles(t)
		n.process(t, main.blocks[:height])
		require.Equal(t, int32(height), n.BestSnapshot().Height)
		done = height
		after, _ := n.inFiles(t)
		require.NoError(t, n.FlushUtxoCache(blockchain.FlushRequired))
		require.NoError(t, n.db.Close())

		return after - before
	}
	forNew := blockchain.Config{SpendFilesForNew: true}
	for _, test := range []struct {
		name  string
		made  blockchain.Config
		files bool
	}{
		{"new", forNew, true},
		{"old", blockchain.Config{}, false},
		{"off", blockchain.Config{SpendFilesForNew: true,
			NoSpendFiles: true}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			requireFiles := func(want bool, entries int) {
				require.Equal(t, want, entries > 0, "after %d", done)
			}
			requireFiles(test.files, connect(open(path, test.made), 120))

			// btcd always sets SpendFilesForNew. It changes nothing
			// for a database that is there.
			requireFiles(test.files, connect(open(path, forNew), 140))
			off := blockchain.Config{NoSpendFiles: true}
			requireFiles(false, connect(open(path, off), 160))
			requireFiles(test.files, connect(open(path, forNew), 180))
			on := blockchain.Config{SpendFiles: true}
			requireFiles(true, connect(open(path, on), 200))
		})
	}
}
