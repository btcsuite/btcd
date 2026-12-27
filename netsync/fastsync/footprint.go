// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"unsafe"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// footprint returns about how much memory a block takes, together with its
// serialization. That is up to five times the size of the latter, because an
// output of 9 bytes becomes a struct with a pointer and a slice.
func footprint(block *wire.MsgBlock, raw []byte) int {
	const (
		pointer = int(unsafe.Sizeof(uintptr(0)))
		slice   = int(unsafe.Sizeof([]byte(nil)))
		in      = int(unsafe.Sizeof(wire.TxIn{})) + pointer
		out     = int(unsafe.Sizeof(wire.TxOut{})) + pointer

		// The checks wrap each transaction and compute both hashes.
		tx = int(unsafe.Sizeof(wire.MsgTx{})+
			unsafe.Sizeof(btcutil.Tx{})) + 2*pointer +
			2*chainhash.HashSize
	)

	// The scripts and witnesses are copies of most of the serialization.
	size := 2 * len(raw)
	for _, t := range block.Transactions {
		size += tx + len(t.TxIn)*in + len(t.TxOut)*out
		for _, i := range t.TxIn {
			size += len(i.Witness) * slice
		}
	}

	return size
}
