// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain/coinstore"
	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// coinNode is a chain with its database and coin store in one directory.
type coinNode struct {
	t      *testing.T
	params chaincfg.Params
	root   string
	db     database.DB
	*BlockChain
}

func newCoinNode(t *testing.T) *coinNode {
	n := &coinNode{t: t, params: chaincfg.RegressionNetParams, root: t.TempDir()}
	n.params.CoinbaseMaturity = 1
	db, err := database.Create("ffldb", n.path("blocks"), n.params.Net)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	return n
}

func (n *coinNode) path(name string) string { return filepath.Join(n.root, name) }

// open opens the chain, with a coin store or without one. The database is closed
// again if that fails.
func (n *coinNode) open(coins bool, change ...func(*Config)) error {
	var err error
	n.db, err = database.Open("ffldb", n.path("blocks"), n.params.Net)
	require.NoError(n.t, err)
	cfg := &Config{
		DB: n.db, ChainParams: &n.params, TimeSource: NewMedianTime(),
		UtxoCacheMaxSize: 1 << 20,
	}
	if coins {
		cfg.CoinDir = n.path("coins")
	}
	for _, f := range change {
		f(cfg)
	}
	n.BlockChain, err = New(cfg)
	if err != nil {
		require.NoError(n.t, n.db.Close())
	}

	return err
}

func (n *coinNode) close() {
	require.NoError(n.t, n.Close())
	require.NoError(n.t, n.db.Close())
}

// copyDir copies a directory that is in use. It starts over when files come and go
// at the same time, so that the copy is of one moment.
func copyDir(t *testing.T, to, from string) {
	list := func() string {
		var b strings.Builder
		err := filepath.Walk(from, func(path string, info os.FileInfo,
			err error) error {

			if err == nil {
				fmt.Fprintln(&b, path, info.Size(), info.ModTime())
			}
			return nil
		})
		require.NoError(t, err)

		return b.String()
	}
	for {
		before := list()
		require.NoError(t, os.RemoveAll(to))
		err := os.CopyFS(to, os.DirFS(from))
		if err == nil && list() == before {
			return
		}
		if err != nil {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	}
}

// kill leaves a node with the files of this one as they are, and drops all that
// this one has in memory. The store is copied first, so it can't be ahead only
// because of the copy.
func (n *coinNode) kill() {
	root := n.t.TempDir()
	copyDir(n.t, filepath.Join(root, "coins"), n.path("coins"))
	copyDir(n.t, filepath.Join(root, "blocks"), n.path("blocks"))
	n.close()
	n.root = root
}

// coinTest makes blocks for a node with a coin store, and passes them to one
// without a store too.
type coinTest struct {
	*testing.T
	rng         *rand.Rand
	node, plain *coinNode

	// blocks has all valid blocks in the order they were made, and free the
	// outputs that can be spent after each of them.
	blocks []*btcutil.Block
	byHash map[chainhash.Hash]*btcutil.Block
	free   map[chainhash.Hash]map[wire.OutPoint]btcutil.Amount

	// ops are all the outpoints there ever were.
	ops []wire.OutPoint
	tip *btcutil.Block
}

func newCoinTest(t *testing.T, seed uint64) *coinTest {
	c := &coinTest{
		T: t, rng: rand.New(rand.NewPCG(seed, 9)),
		node: newCoinNode(t), plain: newCoinNode(t),
		byHash: make(map[chainhash.Hash]*btcutil.Block),
		free:   make(map[chainhash.Hash]map[wire.OutPoint]btcutil.Amount),
	}
	c.tip = btcutil.NewBlock(c.node.params.GenesisBlock)
	c.tip.SetHeight(0)
	c.byHash[*c.tip.Hash()] = c.tip
	require.NoError(t, c.plain.open(false))
	t.Cleanup(func() { c.plain.close() })

	return c
}

// extend adds blocks after another one, and returns the last.
func (c *coinTest) extend(prev *btcutil.Block, count int) *btcutil.Block {
	for range count {
		free := maps.Clone(c.free[*prev.Hash()])
		if free == nil {
			free = make(map[wire.OutPoint]btcutil.Amount)
		}
		var spends []*testhelper.SpendableOut
		for range c.rng.IntN(4) {
			op := c.ops[c.rng.IntN(len(c.ops))]
			if amount := free[op]; amount > 1 {
				delete(free, op)
				spends = append(spends, &testhelper.SpendableOut{
					PrevOut: op, Amount: amount,
				})
			}
		}
		block, outs, err := newBlock(c.plain.BlockChain, prev, spends)
		require.NoError(c, err)

		// Spend an output in the block that makes it.
		msg := block.MsgBlock()
		if len(outs) > 1 && c.rng.IntN(2) == 0 {
			tx := testhelper.CreateSpendTx(outs[1], 0)
			out := testhelper.MakeSpendableOutForTx(tx, 0)
			c.ops = append(c.ops, outs[1].PrevOut)
			outs[1] = &out
			msg.Transactions = append(msg.Transactions, tx)
			msg.Header.MerkleRoot = calcMerkleRoot(msg.Transactions)
		}

		// The version makes sure that no two blocks are the same.
		msg.Header.Version += int32(len(c.blocks))
		require.True(c, testhelper.SolveBlock(&msg.Header))
		block = btcutil.NewBlock(msg)
		block.SetHeight(prev.Height() + 1)
		for _, out := range outs {
			free[out.PrevOut] = out.Amount
			c.ops = append(c.ops, out.PrevOut)
		}
		c.free[*block.Hash()] = free
		c.byHash[*block.Hash()] = block
		c.blocks = append(c.blocks, block)
		for _, n := range []*coinNode{c.node, c.plain} {
			_, _, err := n.ProcessBlock(block, BFNone)
			require.NoError(c, err)
		}
		prev = block
	}

	return prev
}

// back returns the block a number of blocks below the tip.
func (c *coinTest) back(depth int) *btcutil.Block {
	block := c.tip
	for range min(depth, int(block.Height())) {
		block = c.byHash[block.MsgBlock().Header.PrevBlock]
	}

	return block
}

// check compares some of the coins.
func (c *coinTest) check(count int) {
	require.Equal(c, *c.tip.Hash(), c.plain.BestSnapshot().Hash)
	require.Equal(c, *c.tip.Hash(), c.node.BestSnapshot().Hash)
	for range count {
		op := c.ops[c.rng.IntN(len(c.ops))]
		want, err := c.plain.FetchUtxoEntry(op)
		require.NoError(c, err)
		got, err := c.node.FetchUtxoEntry(op)
		require.NoError(c, err)
		_, free := c.free[*c.tip.Hash()][op]
		require.Equal(c, free, got != nil && !got.IsSpent(), op)
		if want == nil || want.IsSpent() {
			require.Nil(c, got)
			continue
		}
		require.Equal(c, want.Amount(), got.Amount())
		require.Equal(c, want.PkScript(), got.PkScript())
		require.Equal(c, want.BlockHeight(), got.BlockHeight())
		require.Equal(c, want.IsCoinBase(), got.IsCoinBase())
	}
}

// checkAll writes all to disk, and compares all coins in both directions.
func (c *coinTest) checkAll() {
	require.NoError(c, c.plain.FlushUtxoCache(FlushRequired))
	require.NoError(c, c.node.FlushUtxoCache(FlushRequired))
	n, err := VerifyCoins(c.plain.db, c.node.utxoCache.coins.store)
	require.NoError(c, err)
	require.Len(c, c.free[*c.tip.Hash()], n)
}

// catchUp passes the node the blocks that it has lost.
func (c *coinTest) catchUp() {
	for _, block := range c.blocks {
		has, err := c.node.HaveBlock(block.Hash())
		require.NoError(c, err)
		if !has {
			_, _, err := c.node.ProcessBlock(block, BFNone)
			require.NoError(c, err)
		}
	}

	// The last block may have been stored right before the crash, but not
	// connected. It is once another one follows.
	if c.node.BestSnapshot().Hash != *c.tip.Hash() {
		c.tip = c.extend(c.tip, 1)
	}
}

// reopen opens the closed node with a coin store. That may take the blocks if it
// has none that can be used.
func (c *coinTest) reopen(change ...func(*Config)) {
	err := c.node.open(true, change...)
	if err != nil {
		require.ErrorContains(c, err, "--rebuildutxoset")
		require.NoError(c, c.node.open(true, func(cfg *Config) {
			cfg.RebuildUtxoSet = true
		}))
	}
}

// TestCoinStoreModel compares a chain that has a coin store with one that has none
// through random reorganizations, restarts and crashes, and changes of the option.
func TestCoinStoreModel(t *testing.T) {
	seeds, steps := 8, 60
	if testing.Short() {
		seeds = 2
	}
	for seed := range seeds {
		// Not in parallel, as chains share the clocks of the deployments.
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			testCoinStoreModel(t, uint64(seed), steps)
		})
	}
}

func testCoinStoreModel(t *testing.T, seed uint64, steps int) {
	c := newCoinTest(t, seed)

	// Half of the nodes have a UTXO set already.
	require.NoError(t, c.node.open(seed%2 == 0))
	c.ops = append(c.ops, wire.OutPoint{})
	c.tip = c.extend(c.tip, 30)
	if seed%2 == 1 {
		if seed%4 == 1 {
			require.NoError(t, c.node.FlushUtxoCache(FlushRequired))
			c.tip = c.extend(c.tip, 10)
		}
		c.node.close()
		require.NoError(t, c.node.open(true))
	}
	defer func() { c.node.close() }()

	for range steps {
		switch op := c.rng.IntN(20); op {
		default:
			c.tip = c.extend(c.tip, 1+c.rng.IntN(60))

		case 0, 1, 2, 3, 4:
			// Most forks are short, and some go back to blocks that
			// have left memory.
			depth := 1 + c.rng.IntN(8)
			if op == 0 {
				depth = c.rng.IntN(170)
			}
			from := c.back(depth)
			c.tip = c.extend(from,
				int(c.tip.Height()-from.Height())+1)

		case 5, 6:
			c.checkAll()

		case 7:
			c.node.close()
			c.reopen()

		case 8, 9, 10, 11:
			c.node.kill()
			store, err := coinstore.Open(c.node.path("coins"),
				coinstore.DefaultOptions())
			require.NoError(t, err)
			_, buried := store.Buried()
			require.NoError(t, store.Close())
			require.NoError(t, c.node.open(true))

			// The database must have that block, or the store is lost.
			require.True(t, c.node.bestChain.Contains(
				c.node.index.LookupNode(&buried)))
			require.NoError(t, c.node.utxoCache.coins.fail)
			c.catchUp()

		case 12:
			// Go on without the store for a while.
			c.node.close()
			err := c.node.open(false)
			if err != nil {
				require.ErrorContains(t, err, "not in the best")
				require.NoError(t, c.node.open(false,
					func(cfg *Config) {
						cfg.RebuildUtxoSet = true
					},
				))
			}
			c.check(20)
			c.tip = c.extend(c.back(c.rng.IntN(3)), 4)
			c.node.close()
			c.reopen()

		case 13:
			c.node.close()
			require.NoError(t, c.node.open(true, func(cfg *Config) {
				cfg.RebuildUtxoSet = true
			}))

		case 14:
			// The set in the database may be too old, and on another
			// branch.
			c.node.close()
			require.NoError(t, coinstore.Remove(c.node.path("coins")))
			require.NoError(t, os.Remove(c.node.path("coins")))
			c.reopen()

		case 15:
			// Without other branches there, it is clear what is
			// reconsidered.
			c.tip = c.extend(c.tip, 4)
			hash := *c.back(c.rng.IntN(4)).Hash()
			require.NoError(t, c.node.InvalidateBlock(&hash))
			require.NoError(t, c.node.ReconsiderBlock(&hash))
		}
		c.check(50)
	}
	c.checkAll()
}

// failDB is a database whose next transaction fails when it commits.
type failDB struct {
	database.DB
	fail bool
}

var errFailDB = errors.New("no space left")

func (d *failDB) Update(fn func(database.Tx) error) error {
	return d.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil || !d.fail {
			return err
		}
		d.fail = false

		return errFailDB
	})
}

func (d *failDB) Flush() error { return d.DB.(database.Flusher).Flush() }

// TestCoinStoreFailedCommit checks what is left when the database can't commit a
// block, or that one is gone.
func TestCoinStoreFailedCommit(t *testing.T) {
	c := newCoinTest(t, 1)
	var db *failDB
	wrap := func(cfg *Config) {
		db = &failDB{DB: cfg.DB}
		cfg.DB = db
	}
	require.NoError(t, c.node.open(true, wrap))
	c.ops = append(c.ops, wire.OutPoint{})
	c.tip = c.extend(c.tip, 20)
	coins := c.node.utxoCache.coins

	// The store never hears of a block that wasn't connected.
	node := c.node.bestChain.Tip()
	block, _, err := newBlock(c.plain.BlockChain, c.tip, nil)
	require.NoError(t, err)
	stxos := []SpentTxOut{}
	require.NoError(t, coins.prepare(block, &stxos))
	require.Error(t, coins.connect(&node.hash))
	require.ErrorContains(t, coins.fail, "started again")
	_, err = c.node.FetchUtxoEntry(c.ops[1])
	require.ErrorContains(t, err, "started again")
	c.node.close()
	require.NoError(t, c.node.open(true, wrap))
	c.check(20)

	// The store has already gone back when the commit fails.
	node = c.node.bestChain.Tip()
	view := NewUtxoViewpoint()
	view.SetBestHash(&node.hash)
	view.coins = c.node.utxoCache.coins
	require.NoError(t, view.fetchInputUtxos(c.node.utxoCache, c.tip))
	var spent []SpentTxOut
	require.NoError(t, db.View(func(tx database.Tx) error {
		spent, err = dbFetchSpendJournalEntry(tx, c.tip)
		return err
	}))
	require.NoError(t, view.disconnectTransactions(db, c.tip, spent))
	db.fail = true
	require.ErrorIs(t, c.node.disconnectBlock(node, c.tip, view), errFailDB)
	require.ErrorIs(t, c.node.FlushUtxoCache(FlushRequired), errFailDB)
	c.node.close()
	require.NoError(t, c.node.open(true))
	c.check(20)
	c.checkAll()
	c.node.close()
}

// TestCoinSetPrepare goes through what no valid block of today does.
func TestCoinSetPrepare(t *testing.T) {
	node := newCoinNode(t)
	require.NoError(t, node.open(true))
	defer node.close()
	coins := node.utxoCache.coins
	prev, height := *node.params.GenesisHash, int32(0)
	connect := func(txs ...*wire.MsgTx) ([]SpentTxOut, error) {
		block := btcutil.NewBlock(&wire.MsgBlock{
			Header:       wire.BlockHeader{PrevBlock: prev},
			Transactions: txs,
		})
		block.SetHeight(height + 1)
		var stxos []SpentTxOut
		if err := coins.prepare(block, &stxos); err != nil {
			return nil, err
		}
		require.NoError(t, coins.connect(block.Hash()))
		prev, height = *block.Hash(), height+1

		return stxos, nil
	}
	count := func() uint64 {
		require.NoError(t, coins.store.Flush())
		return coins.store.Stats().Coins
	}
	spend := func(op wire.OutPoint) *wire.MsgTx {
		return testhelper.CreateSpendTx(
			&testhelper.SpendableOut{PrevOut: op, Amount: 10}, 1,
		)
	}

	// A coinbase replaces the one with the same hash, as two on mainnet do.
	coinbase := testhelper.CreateCoinbaseTx(1, 10)
	op := wire.OutPoint{Hash: coinbase.TxHash()}
	for range 2 {
		_, err := connect(coinbase)
		require.NoError(t, err)
		require.EqualValues(t, 1, count())
		entry, err := node.FetchUtxoEntry(op)
		require.NoError(t, err)
		require.Equal(t, height, entry.BlockHeight())
		require.True(t, entry.IsCoinBase())

		// Old journal entries only name the transaction.
		entry, err = coins.fetchByHash(&op.Hash)
		require.NoError(t, err)
		require.Equal(t, height, entry.BlockHeight())
	}
	entry, err := coins.fetchByHash(&chainhash.Hash{1})
	require.NoError(t, err)
	require.Nil(t, entry)

	// Nothing can be spent twice, before it is made, or if it can't be
	// spent.
	other := testhelper.CreateCoinbaseTx(2, 10)
	first := spend(op)
	second := spend(wire.OutPoint{Hash: first.TxHash()})
	for _, txs := range [][]*wire.MsgTx{
		{other, first, spend(op)},
		{other, second, first},
		{other, first, second, spend(wire.OutPoint{Hash: first.TxHash()})},
		{other, first, spend(wire.OutPoint{Hash: first.TxHash(), Index: 1})},
	} {
		_, err := connect(txs...)
		require.ErrorContains(t, err, "missing input")
	}

	stxos, err := connect(other, first, second)
	require.NoError(t, err)
	require.Equal(t, []SpentTxOut{
		{Amount: 10, PkScript: testhelper.OpTrueScript, Height: 2,
			IsCoinBase: true},
		{Amount: 9, PkScript: testhelper.OpTrueScript, Height: 3},
	}, stxos)
	require.EqualValues(t, 2, count())
}

// TestCoinStoreDefault checks which databases use the coin store without being
// told to: those that were made with CoinStoreForNew.
func TestCoinStoreDefault(t *testing.T) {
	uses := func(n *coinNode) bool { return n.utxoCache.coins != nil }
	for _, test := range []struct {
		name     string
		forNew   bool
		explicit bool
		recorded bool
	}{
		{name: "new", forNew: true, recorded: true},
		{name: "old"},
		{name: "asked once", explicit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newCoinTest(t, 3)
			n := c.node
			def := func(cfg *Config) {
				cfg.DefaultCoinDir = n.path("coins")
				cfg.CoinStoreForNew = true
			}

			// btcd sets both fields for every database. Only the first
			// start decides what is recorded.
			made := def
			if !test.forNew {
				made = func(*Config) {}
			}
			require.NoError(t, n.open(test.explicit, made))
			require.Equal(t, test.recorded || test.explicit, uses(n))
			recorded, err := CoinStoreByDefault(n.db)
			require.NoError(t, err)
			require.Equal(t, test.recorded, recorded)
			c.ops = append(c.ops, wire.OutPoint{})
			c.tip = c.extend(c.tip, 10)
			n.close()

			require.NoError(t, n.open(false, def))
			require.Equal(t, test.recorded, uses(n))
			c.check(20)
			c.tip = c.extend(c.tip, 5)
			n.close()

			// Without a directory, the set in the database is used
			// again, and catches up.
			require.NoError(t, n.open(false))
			require.False(t, uses(n))
			c.check(20)
			c.tip = c.extend(c.tip, 5)
			n.close()

			require.NoError(t, n.open(false, def))
			require.Equal(t, test.recorded, uses(n))
			c.check(20)
			n.close()
		})
	}
}

// TestCoinStoreUnknown checks that a store is refused, and stays, if it belongs to
// another chain and nothing can replace it.
func TestCoinStoreUnknown(t *testing.T) {
	c := newCoinTest(t, 2)
	require.NoError(t, c.node.open(true))
	c.ops = append(c.ops, wire.OutPoint{})
	c.tip = c.extend(c.tip, 10)
	c.node.close()

	dir := c.node.path("coins")
	require.NoError(t, coinstore.Remove(dir))
	store, err := coinstore.New(
		dir, chainhash.Hash{7}, coinstore.DefaultOptions(),
	)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// The set in the database is that of the genesis block, so the store is
	// made again from all blocks.
	require.NoError(t, c.node.open(true))
	c.check(20)
	c.node.close()

	// A damaged one isn't replaced without being asked to.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "MANIFEST"), []byte("x"), 0o600,
	))
	require.ErrorContains(t, c.node.open(true), "--rebuildutxoset")
	require.NoError(t, c.node.open(true, func(cfg *Config) {
		cfg.RebuildUtxoSet = true
	}))
	c.check(20)
	c.checkAll()
	c.node.close()
}

// prunedDB is a database that has lost one block to pruning.
type prunedDB struct {
	database.DB
	gone chainhash.Hash
}

type prunedTx struct {
	database.Tx
	gone chainhash.Hash
}

func (d *prunedDB) Flush() error { return d.DB.(database.Flusher).Flush() }

func (d *prunedDB) View(fn func(database.Tx) error) error {
	return d.DB.View(func(tx database.Tx) error {
		return fn(&prunedTx{tx, d.gone})
	})
}

func (tx *prunedTx) BeenPruned() (bool, error) { return true, nil }

func (tx *prunedTx) HasBlock(hash *chainhash.Hash) (bool, error) {
	if *hash == tx.gone {
		return false, nil
	}

	return tx.Tx.HasBlock(hash)
}

// TestCoinStorePruned checks that a set is refused if any block after it is pruned,
// and that the coin store doesn't need that block.
func TestCoinStorePruned(t *testing.T) {
	c := newCoinTest(t, 3)
	require.NoError(t, c.node.open(true))
	c.ops = append(c.ops, wire.OutPoint{})
	c.tip = c.extend(c.tip, 10)
	require.NoError(t, c.node.FlushUtxoCache(FlushRequired))
	c.node.close()
	wrap := func(cfg *Config) {
		cfg.DB = &prunedDB{DB: cfg.DB, gone: *c.blocks[4].Hash()}
	}
	require.ErrorContains(t, c.node.open(false, wrap), "were pruned")
	require.NoError(t, c.node.open(true, wrap))
	c.check(20)
	c.node.close()

	// Neither set can be used without the store.
	require.NoError(t, coinstore.Remove(c.node.path("coins")))
	require.ErrorContains(t, c.node.open(true, wrap), "were pruned")
}
