// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package schnorr

import (
	"crypto/sha256"
	"encoding/binary"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/internal/curve"
)

// BatchItem is one signature check in a batch: Sig must verify for Hash (32
// bytes) under PubKey, exactly as in Sig.Verify(Hash, PubKey).
type BatchItem struct {
	Sig    *Signature
	Hash   []byte
	PubKey *btcec.PublicKey
}

// minBatch is the smallest batch checked with the batch equation; smaller
// ones are cheaper to verify one by one.
const minBatch = 8

// batchSeedTag domain-separates the randomizer seed.
var batchSeedTag = []byte("btcd/schnorr/batch/v1")

// BatchVerify reports whether every signature in items is valid. It uses
// the BIP-340 batch verification equation, which is much cheaper per
// signature than verifying each one for large batches.
//
// A true result means each item would pass Verify (except with probability
// about 2^-128). A false result means at least one item fails; use
// BatchVerifyEach to learn which.
//
// The randomizers are derived from a SHA-256 hash of every input, as
// BIP-340 recommends, so the result is deterministic and an attacker who
// picks the signatures cannot predict them.
func BatchVerify(items []BatchItem) bool {
	if len(items) < minBatch {
		for i := range items {
			if !items[i].verify() {
				return false
			}
		}
		return true
	}

	batch := make([]curve.SchnorrBatchItem, len(items))
	seed := sha256.New()
	seed.Write(batchSeedTag)
	for i := range items {
		it := &items[i]
		if len(it.Hash) != scalarSize {
			return false
		}
		pt, px, ok := xOnlyPoint(it.PubKey)
		if !ok {
			// Not a valid point: Verify rejects it too.
			return false
		}
		b := &batch[i]
		b.RX, b.E = challenge(it.Sig, &px, it.Hash)
		b.S = it.Sig.s
		b.Pub = pt

		var sb [32]byte
		it.Sig.s.PutBytes(&sb)
		seed.Write(px[:])
		seed.Write(it.Hash)
		seed.Write(b.RX[:])
		seed.Write(sb[:])
	}
	var seedSum [32]byte
	seed.Sum(seedSum[:0])

	// a_i = the first 128 bits of SHA-256(seed || i), for i >= 1.
	var buf [36]byte
	copy(buf[:32], seedSum[:])
	for i := 1; i < len(batch); i++ {
		binary.BigEndian.PutUint32(buf[32:], uint32(i))
		h := sha256.Sum256(buf[:])
		var ab [32]byte
		copy(ab[16:], h[:16])
		batch[i].A.SetBytes(&ab)
		if batch[i].A.IsZero() {
			batch[i].A.SetInt(1)
		}
	}

	valid, ok := curve.VerifySchnorrBatch(batch)
	if !ok {
		for i := range items {
			if !items[i].verify() {
				return false
			}
		}
		return true
	}
	return valid
}

// BatchVerifyEach sets results[i] to whether items[i] is valid and reports
// whether all are. results must be at least as long as items. When every
// signature is valid this costs one BatchVerify; otherwise the items are
// checked one by one.
func BatchVerifyEach(items []BatchItem, results []bool) bool {
	results = results[:len(items)]
	if BatchVerify(items) {
		for i := range results {
			results[i] = true
		}
		return true
	}
	all := true
	for i := range items {
		results[i] = items[i].verify()
		all = all && results[i]
	}
	return all
}

func (it *BatchItem) verify() bool {
	return it.Sig.Verify(it.Hash, it.PubKey)
}
