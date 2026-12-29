// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
)

// SchnorrBatch collects the BIP-340 signature checks of one or more script
// executions so that they can be verified together with the batch equation.
//
// Deferring is exact for consensus: an invalid non-empty BIP-340 signature
// always makes its script fail (BIP-341 key spends, and the NULLFAIL rule of
// BIP-342 for OP_CHECKSIG, OP_CHECKSIGVERIFY and OP_CHECKSIGADD), so a script
// that runs to success with its Schnorr checks deferred is valid if and only
// if every deferred check holds. The caller must therefore treat an input as
// valid only when its execution succeeds and Verify returns true for a batch
// that holds its checks, and must not add anything to a signature cache
// before that.
//
// A SchnorrBatch is not safe for concurrent use.
type SchnorrBatch struct {
	items []schnorr.BatchItem
}

// NewSchnorrBatch returns an empty batch.
func NewSchnorrBatch() *SchnorrBatch {
	return &SchnorrBatch{}
}

func (b *SchnorrBatch) add(sig *schnorr.Signature, hash []byte,
	pub *btcec.PublicKey) {

	h := make([]byte, len(hash))
	copy(h, hash)
	b.items = append(b.items, schnorr.BatchItem{
		Sig: sig, Hash: h, PubKey: pub,
	})
}

// Len returns the number of deferred checks.
func (b *SchnorrBatch) Len() int {
	return len(b.items)
}

// Verify reports whether every deferred check holds.
func (b *SchnorrBatch) Verify() bool {
	return schnorr.BatchVerify(b.items)
}

// Truncate drops every check after the first n, such as those added by an
// execution that failed.
func (b *SchnorrBatch) Truncate(n int) {
	clear(b.items[n:])
	b.items = b.items[:n]
}

// Reset empties the batch so it can be reused.
func (b *SchnorrBatch) Reset() {
	clear(b.items)
	b.items = b.items[:0]
}

// DeferSchnorrChecks makes the engine hand its BIP-340 signature checks to
// batch instead of verifying them during Execute. See SchnorrBatch for what
// the caller must then do. It must be called before Execute.
func (vm *Engine) DeferSchnorrChecks(batch *SchnorrBatch) {
	vm.schnorrBatch = batch
}
