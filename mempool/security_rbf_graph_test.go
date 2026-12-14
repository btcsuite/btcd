package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

func makeRBFGraphTx(inputs []wire.OutPoint, outputs int) *btcutil.Tx {
	tx := wire.NewMsgTx(2)
	for _, input := range inputs {
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: input,
			Sequence:         wire.MaxTxInSequenceNum,
		})
	}
	for i := 0; i < outputs; i++ {
		tx.AddTxOut(&wire.TxOut{
			Value:    1,
			PkScript: []byte{txscript.OP_TRUE},
		})
	}
	return btcutil.NewTx(tx)
}

func addRBFGraphTx(pool *TxPool, tx *btcutil.Tx) {
	desc := &TxDesc{}
	desc.Tx = tx
	pool.pool[*tx.Hash()] = desc
	for _, input := range tx.MsgTx().TxIn {
		pool.outpoints[input.PreviousOutPoint] = tx
	}
}

func makeRBFGraphChain(length int) (*TxPool, []*btcutil.Tx, wire.OutPoint) {
	pool := &TxPool{
		pool:      make(map[chainhash.Hash]*TxDesc),
		outpoints: make(map[wire.OutPoint]*btcutil.Tx),
	}
	var rootHash chainhash.Hash
	rootHash[0] = 1
	root := wire.OutPoint{Hash: rootHash}
	prev := root
	txs := make([]*btcutil.Tx, 0, length)
	for i := 0; i < length; i++ {
		tx := makeRBFGraphTx([]wire.OutPoint{prev}, 1)
		if i == 0 {
			tx.MsgTx().TxIn[0].Sequence = MaxRBFSequence
		}
		addRBFGraphTx(pool, tx)
		txs = append(txs, tx)
		prev = wire.OutPoint{Hash: *tx.Hash()}
	}
	return pool, txs, root
}

// TestRBFConflictLimitStopsTraversal checks that an over-limit replacement
// stops collecting descendants once the rejection is certain.
func TestRBFConflictLimitStopsTraversal(t *testing.T) {
	pool, txs, root := makeRBFGraphChain(256)
	replacement := makeRBFGraphTx([]wire.OutPoint{root}, 1)
	conflicts := pool.txConflicts(replacement)
	if got, want := len(conflicts), MaxReplacementEvictions+1; got != want {
		t.Fatalf("conflict count: got %d, want %d", got, want)
	}
	for _, tx := range txs[:MaxReplacementEvictions+1] {
		if _, ok := conflicts[*tx.Hash()]; !ok {
			t.Fatalf("missing conflict %v", tx.Hash())
		}
	}
	if _, ok := conflicts[*txs[MaxReplacementEvictions+1].Hash()]; ok {
		t.Fatal("traversed past the eviction limit")
	}
	if _, err := pool.validateReplacement(replacement, 1); err == nil {
		t.Fatal("accepted an over-limit replacement")
	}
}

// TestRBFAncestorWalkAllocations checks that a long unconfirmed chain does
// not allocate a complete ancestor map at each link.
func TestRBFAncestorWalkAllocations(t *testing.T) {
	pool, txs, _ := makeRBFGraphChain(256)
	tip := wire.OutPoint{Hash: *txs[len(txs)-1].Hash()}
	replacement := makeRBFGraphTx([]wire.OutPoint{tip}, 1)
	ancestors := pool.txAncestors(replacement)
	if got := len(ancestors); got != len(txs) {
		t.Fatalf("ancestor count: got %d, want %d", got, len(txs))
	}
	allocs := testing.AllocsPerRun(3, func() {
		pool.txAncestors(replacement)
	})
	if allocs > 128 {
		t.Fatalf("ancestor walk allocated %.0f times for %d links", allocs, len(txs))
	}
}

// TestRBFSharedSignalCache checks that inherited signaling and non-signaling
// branches keep their distinct answers when a replacement has many conflicts.
func TestRBFSharedSignalCache(t *testing.T) {
	pool, txs, _ := makeRBFGraphChain(64)
	tip := wire.OutPoint{Hash: *txs[len(txs)-1].Hash()}
	branch := makeRBFGraphTx([]wire.OutPoint{tip}, 2)
	addRBFGraphTx(pool, branch)

	inputs := make([]wire.OutPoint, 2)
	for i := range inputs {
		inputs[i] = wire.OutPoint{Hash: *branch.Hash(), Index: uint32(i)}
		addRBFGraphTx(pool, makeRBFGraphTx([]wire.OutPoint{inputs[i]}, 1))
	}
	replacement := makeRBFGraphTx(inputs, 1)
	if ok, err := pool.checkPoolDoubleSpend(replacement); err != nil || !ok {
		t.Fatalf("expected inherited replacement signaling: %v", err)
	}

	var unrelatedHash chainhash.Hash
	unrelatedHash[0] = 2
	unrelated := wire.OutPoint{Hash: unrelatedHash}
	addRBFGraphTx(pool, makeRBFGraphTx([]wire.OutPoint{unrelated}, 1))
	mixed := makeRBFGraphTx(append(inputs, unrelated), 1)
	if ok, err := pool.checkPoolDoubleSpend(mixed); err == nil || ok {
		t.Fatal("accepted a non-signaling conflicting input")
	}
}

// BenchmarkRBFGraphCost measures the three graph walks reached by rejected
// replacement transactions.
func BenchmarkRBFGraphCost(b *testing.B) {
	pool, txs, root := makeRBFGraphChain(512)
	firstConflict := makeRBFGraphTx([]wire.OutPoint{root}, 1)
	tip := wire.OutPoint{Hash: *txs[len(txs)-1].Hash()}
	newInput := makeRBFGraphTx([]wire.OutPoint{tip}, 1)

	b.Run("descendant_conflicts", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			pool.txConflicts(firstConflict)
		}
	})
	b.Run("ancestor_walk", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			pool.txAncestors(newInput)
		}
	})

	const fanout = 64
	branch := makeRBFGraphTx([]wire.OutPoint{tip}, fanout)
	addRBFGraphTx(pool, branch)
	conflictingInputs := make([]wire.OutPoint, fanout)
	for i := range conflictingInputs {
		conflictingInputs[i] = wire.OutPoint{
			Hash: *branch.Hash(), Index: uint32(i),
		}
		child := makeRBFGraphTx([]wire.OutPoint{conflictingInputs[i]}, 1)
		addRBFGraphTx(pool, child)
	}
	replacement := makeRBFGraphTx(conflictingInputs, 1)
	b.Run("inherited_signal", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if ok, err := pool.checkPoolDoubleSpend(replacement); err != nil || !ok {
				b.Fatalf("expected replaceable conflicts: %v", err)
			}
		}
	})
}
