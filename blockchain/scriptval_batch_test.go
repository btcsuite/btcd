// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// batchTestKey returns a deterministic private key for index i.
func batchTestKey(i int) *btcec.PrivateKey {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(i))
	h := sha256.Sum256(append([]byte("scriptval batch test"), b[:]...))
	k, _ := btcec.PrivKeyFromBytes(h[:])
	return k
}

// sigRef names one signature in a block's witnesses: transaction, input and
// witness element.
type sigRef struct {
	tx, in, elem int
	schnorr      bool
}

// batchTestBlock builds a block spending numTx*inPerTx outputs of a funding
// transaction, cycling through taproot key spends, tapscript spends of a
// 2-of-3 CHECKSIG/CHECKSIGADD leaf with one empty signature, and P2WPKH
// spends. It returns the block, a view holding the funding outputs, and every
// non-empty signature in the block.
func batchTestBlock(t testing.TB, numTx, inPerTx int) (*btcutil.Block,
	*UtxoViewpoint, []sigRef) {

	t.Helper()

	const amt = 100_000
	n := numTx * inPerTx

	// The tapscript leaf: <pk1> CHECKSIG <pk2> CHECKSIGADD <pk3>
	// CHECKSIGADD 2 NUMEQUAL.
	leafKeys := []*btcec.PrivateKey{
		batchTestKey(1_000_001), batchTestKey(1_000_002),
		batchTestKey(1_000_003),
	}
	leafScript, err := txscript.NewScriptBuilder().
		AddData(schnorr.SerializePubKey(leafKeys[0].PubKey())).
		AddOp(txscript.OP_CHECKSIG).
		AddData(schnorr.SerializePubKey(leafKeys[1].PubKey())).
		AddOp(txscript.OP_CHECKSIGADD).
		AddData(schnorr.SerializePubKey(leafKeys[2].PubKey())).
		AddOp(txscript.OP_CHECKSIGADD).
		AddInt64(2).
		AddOp(txscript.OP_NUMEQUAL).
		Script()
	if err != nil {
		t.Fatal(err)
	}
	leaf := txscript.NewBaseTapLeaf(leafScript)
	tree := txscript.AssembleTaprootScriptTree(leaf)
	internal := batchTestKey(1_000_000)
	ctrl := tree.LeafMerkleProofs[0].ToControlBlock(internal.PubKey())
	ctrlBytes, err := ctrl.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	root := tree.RootNode.TapHash()
	scriptOut := txscript.ComputeTaprootOutputKey(internal.PubKey(), root[:])
	scriptPk, err := txscript.PayToTaprootScript(scriptOut)
	if err != nil {
		t.Fatal(err)
	}

	// Funding outputs.
	fund := wire.NewMsgTx(2)
	fund.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: 7},
	})
	keys := make([]*btcec.PrivateKey, n)
	for i := 0; i < n; i++ {
		keys[i] = batchTestKey(i)
		var pk []byte
		switch i % 3 {
		case 0:
			out := txscript.ComputeTaprootKeyNoScript(keys[i].PubKey())
			pk, err = txscript.PayToTaprootScript(out)
		case 1:
			pk = scriptPk
		case 2:
			h := address.Hash160(keys[i].PubKey().SerializeCompressed())
			pk, err = txscript.NewScriptBuilder().
				AddOp(txscript.OP_0).AddData(h).Script()
		}
		if err != nil {
			t.Fatal(err)
		}
		fund.AddTxOut(wire.NewTxOut(amt, pk))
	}
	view := NewUtxoViewpoint()
	view.AddTxOuts(btcutil.NewTx(fund), 1)
	fundHash := fund.TxHash()

	coinbase := wire.NewMsgTx(1)
	coinbase.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: math.MaxUint32},
		SignatureScript:  []byte{0x51, 0x51},
	})
	coinbase.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_TRUE}))
	block := &wire.MsgBlock{Transactions: []*wire.MsgTx{coinbase}}

	var sigs []sigRef
	for ti := 0; ti < numTx; ti++ {
		tx := wire.NewMsgTx(2)
		for j := 0; j < inPerTx; j++ {
			idx := uint32(ti*inPerTx + j)
			tx.AddTxIn(wire.NewTxIn(
				wire.NewOutPoint(&fundHash, idx), nil, nil,
			))
		}
		tx.AddTxOut(wire.NewTxOut(amt, []byte{txscript.OP_TRUE}))
		sigHashes := txscript.NewTxSigHashes(tx, view)

		for j := 0; j < inPerTx; j++ {
			i := ti*inPerTx + j
			pk := fund.TxOut[i].PkScript
			switch i % 3 {
			case 0:
				hashType := txscript.SigHashDefault
				if i%2 == 1 {
					hashType = txscript.SigHashAll
				}
				w, err := txscript.TaprootWitnessSignature(
					tx, sigHashes, j, amt, pk, hashType,
					keys[i],
				)
				if err != nil {
					t.Fatal(err)
				}
				tx.TxIn[j].Witness = w
				sigs = append(sigs, sigRef{ti + 1, j, 0, true})

			case 1:
				// Signatures for pk3, pk2 (empty) and pk1.
				sign := func(k *btcec.PrivateKey) []byte {
					s, err := txscript.RawTxInTapscriptSignature(
						tx, sigHashes, j, amt, pk, leaf,
						txscript.SigHashDefault, k,
					)
					if err != nil {
						t.Fatal(err)
					}
					return s
				}
				tx.TxIn[j].Witness = wire.TxWitness{
					sign(leafKeys[2]), {}, sign(leafKeys[0]),
					leafScript, ctrlBytes,
				}
				sigs = append(sigs,
					sigRef{ti + 1, j, 0, true},
					sigRef{ti + 1, j, 2, true})

			case 2:
				w, err := txscript.WitnessSignature(
					tx, sigHashes, j, amt, pk,
					txscript.SigHashAll, keys[i], true,
				)
				if err != nil {
					t.Fatal(err)
				}
				tx.TxIn[j].Witness = w
				sigs = append(sigs, sigRef{ti + 1, j, 0, false})
			}
		}
		block.Transactions = append(block.Transactions, tx)
	}

	return btcutil.NewBlock(block), view, sigs
}

// blockCoins returns the coins of all inputs of a block, which are in the view.
func blockCoins(view *UtxoViewpoint, block *btcutil.Block) []SpentTxOut {
	var coins []SpentTxOut
	for _, tx := range block.Transactions()[1:] {
		for _, txIn := range tx.MsgTx().TxIn {
			coin := view.LookupEntry(txIn.PreviousOutPoint)
			coins = append(coins, coin.spentTxOut())
		}
	}

	return coins
}

// errString returns err's text, or "" for nil.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// exactBlockScripts is the reference: every signature verified as it is
// reached, one input at a time.
func exactBlockScripts(block *btcutil.Block, view *UtxoViewpoint,
	flags txscript.ScriptFlags) error {

	items := blockValidateItems(block, blockCoins(view, block), flags, nil)
	return newTxValidator(flags, nil, nil).validateSerialExact(items)
}

// declineAll is an offer for BlockContext.ShareScripts that nobody takes.
func declineAll(func()) bool { return false }

// sometimes returns an offer that is taken half of the time.
func sometimes() func(func()) bool {
	var n atomic.Uint64
	seed := rand.Uint64()

	return func(work func()) bool {
		if (seed>>(n.Add(1)%64))&1 == 0 {
			return false
		}
		go work()

		return true
	}
}

// TestBatchedBlockScripts checks that batching the BIP-340 checks of a block
// gives the same result, and the same error, as verifying every signature on
// its own: for a valid block, and for the block with any one signature
// corrupted, empty, or a valid signature for another key.
func TestBatchedBlockScripts(t *testing.T) {
	t.Parallel()

	flags := txscript.StandardVerifyFlags
	block, view, sigs := batchTestBlock(t, 4, 40)

	check := func(name string, wantValid bool) {
		t.Helper()

		want := errString(exactBlockScripts(block, view, flags))
		if (want == "") != wantValid {
			t.Fatalf("%s: reference result %q, want valid=%v",
				name, want, wantValid)
		}
		for mode, m := range map[string]scriptMode{
			"parallel": {},
			"serial":   {serial: true},
			"alone":    {serial: true, offer: declineAll},
			"shared":   {serial: true, offer: sometimes()},
		} {
			got := errString(checkBlockScripts(
				block, blockCoins(view, block), flags, nil, nil, m,
			))
			if got != want {
				t.Fatalf("%s (%s): got %q, want %q", name, mode,
					got, want)
			}
		}
	}

	// The valid block must pass on the batched path alone, so that
	// batching is really in use.
	items := blockValidateItems(block, blockCoins(view, block), flags, nil)
	v := newTxValidator(flags, nil, nil)
	batch := txscript.NewSchnorrBatch()
	for _, item := range items {
		if err := v.validateItemBatch(item, batch); err != nil {
			t.Fatalf("valid block failed the batched run: %v", err)
		}
	}
	if batch.Len() == 0 || !batch.Verify() {
		t.Fatalf("batch of %d checks failed", batch.Len())
	}
	check("valid", true)

	rng := rand.New(rand.NewSource(1))
	otherSig := block.Transactions()[1].MsgTx().TxIn[0].Witness[0]
	for k, ref := range sigs {
		// Every signature in the block is tried with a flipped bit;
		// a third of them also with the other changes.
		w := block.Transactions()[ref.tx].MsgTx().TxIn[ref.in].Witness
		orig := w[ref.elem]

		bad := append([]byte(nil), orig...)
		bit := rng.Intn(8 * min(len(bad), 64))
		bad[bit/8] ^= 1 << (bit % 8)
		w[ref.elem] = bad
		check("flipped bit", false)

		if ref.schnorr && k%3 == 0 {
			// A valid signature over another message.
			if &orig[0] != &otherSig[0] {
				w[ref.elem] = otherSig[:64]
				check("signature for another message", false)
			}

			// An empty signature: a key spend fails, and in
			// the leaf the count of valid signatures drops to
			// 1, so NUMEQUAL fails.
			w[ref.elem] = []byte{}
			check("empty signature", false)
		}

		w[ref.elem] = orig
	}
	check("restored", true)
}

// TestBatchedBlockScriptsTwoBad checks blocks with two bad signatures, where
// the batched check must still report the first failure in block order.
func TestBatchedBlockScriptsTwoBad(t *testing.T) {
	t.Parallel()

	flags := txscript.StandardVerifyFlags
	block, view, sigs := batchTestBlock(t, 3, 30)
	rng := rand.New(rand.NewSource(2))
	for trial := 0; trial < 40; trial++ {
		a, b := rng.Intn(len(sigs)), rng.Intn(len(sigs))
		var saved [][]byte
		for _, k := range []int{a, b} {
			ref := sigs[k]
			w := block.Transactions()[ref.tx].MsgTx().
				TxIn[ref.in].Witness
			saved = append(saved, w[ref.elem])
			bad := append([]byte(nil), w[ref.elem]...)
			bad[rng.Intn(len(bad))] ^= 0x10
			w[ref.elem] = bad
		}

		want := errString(exactBlockScripts(block, view, flags))
		for mode, m := range map[string]scriptMode{
			"serial": {serial: true},
			"alone":  {serial: true, offer: declineAll},
			"shared": {serial: true, offer: sometimes()},
		} {
			got := errString(checkBlockScripts(
				block, blockCoins(view, block), flags, nil, nil, m,
			))
			if want == "" || got != want {
				t.Fatalf("trial %d (%s): got %q, want %q",
					trial, mode, got, want)
			}
		}

		for i, k := range []int{b, a} {
			ref := sigs[k]
			block.Transactions()[ref.tx].MsgTx().TxIn[ref.in].
				Witness[ref.elem] = saved[1-i]
		}
	}
	if err := exactBlockScripts(block, view, flags); err != nil {
		t.Fatalf("restored block invalid: %v", err)
	}
}

// BenchmarkBlockScripts compares the batched and exact serial checks of a
// block of 300 inputs, two thirds of them taproot.
func BenchmarkBlockScripts(b *testing.B) {
	block, view, _ := batchTestBlock(b, 10, 30)
	flags := txscript.StandardVerifyFlags
	items := blockValidateItems(block, blockCoins(view, block), flags, nil)
	v := newTxValidator(flags, nil, nil)

	b.Run("batched", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if err := v.validateSerial(items); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("alone", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			err := v.validateShared(items, declineAll)
			if err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("exact", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if err := v.validateSerialExact(items); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkSharedBlockScripts checks one large block with the help of goroutines
// that have nothing else to do.
func BenchmarkSharedBlockScripts(b *testing.B) {
	block, view, _ := batchTestBlock(b, 100, 60)
	flags := txscript.StandardVerifyFlags
	items := blockValidateItems(block, blockCoins(view, block), flags, nil)
	v := newTxValidator(flags, nil, nil)

	for _, helpers := range []int{0, 1, 3} {
		b.Run(fmt.Sprintf("helpers=%d", helpers), func(b *testing.B) {
			help := make(chan func())
			defer close(help)
			for range helpers {
				go func() {
					for work := range help {
						work()
					}
				}()
			}
			offer := func(work func()) bool {
				select {
				case help <- work:
					return true
				default:
					return false
				}
			}
			for b.Loop() {
				err := v.validateShared(items, offer)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
