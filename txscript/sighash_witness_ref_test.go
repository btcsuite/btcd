// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// The functions that start with ref write each field to an io.Writer. They are what
// this package used before, and what its signature hashes since SegWit are compared
// with.

func refHashPrevOuts(tx *wire.MsgTx) chainhash.Hash {
	var b bytes.Buffer
	for _, in := range tx.TxIn {
		// First write out the 32-byte transaction ID one of whose
		// outputs are being referenced by this input.
		b.Write(in.PreviousOutPoint.Hash[:])

		// Next, we'll encode the index of the referenced output as a
		// little endian integer.
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], in.PreviousOutPoint.Index)
		b.Write(buf[:])
	}

	return chainhash.HashH(b.Bytes())
}

func refHashSequence(tx *wire.MsgTx) chainhash.Hash {
	var b bytes.Buffer
	for _, in := range tx.TxIn {
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], in.Sequence)
		b.Write(buf[:])
	}

	return chainhash.HashH(b.Bytes())
}

func refHashOutputs(tx *wire.MsgTx) chainhash.Hash {
	var b bytes.Buffer
	for _, out := range tx.TxOut {
		_ = wire.WriteTxOut(&b, 0, 0, out)
	}

	return chainhash.HashH(b.Bytes())
}

func refHashInputAmounts(tx *wire.MsgTx, inputFetcher PrevOutputFetcher) chainhash.Hash {
	var b bytes.Buffer
	for _, txIn := range tx.TxIn {
		prevOut := inputFetcher.FetchPrevOutput(txIn.PreviousOutPoint)

		_ = binary.Write(&b, binary.LittleEndian, prevOut.Value)
	}

	return chainhash.HashH(b.Bytes())
}

func refHashInputScripts(tx *wire.MsgTx, inputFetcher PrevOutputFetcher) chainhash.Hash {
	var b bytes.Buffer
	for _, txIn := range tx.TxIn {
		prevOut := inputFetcher.FetchPrevOutput(txIn.PreviousOutPoint)

		_ = wire.WriteVarBytes(&b, 0, prevOut.PkScript)
	}

	return chainhash.HashH(b.Bytes())
}

func refWitnessSignatureHash(subScript []byte, sigHashes *TxSigHashes,
	hashType SigHashType, tx *wire.MsgTx, idx int, amt int64) ([]byte, error) {

	// As a sanity check, ensure the passed input index for the transaction
	// is valid.
	//
	// TODO(roasbeef): check needs to be lifted elsewhere?
	if idx > len(tx.TxIn)-1 {
		return nil, fmt.Errorf("idx %d but %d txins", idx, len(tx.TxIn))
	}

	sigHashBytes := chainhash.DoubleHashRaw(func(w io.Writer) error {
		var scratch [8]byte

		// First write out, then encode the transaction's version
		// number.
		binary.LittleEndian.PutUint32(scratch[:], uint32(tx.Version))
		_, _ = w.Write(scratch[:4])

		// Next write out the possibly pre-calculated hashes for the
		// sequence numbers of all inputs, and the hashes of the
		// previous outs for all outputs.
		var zeroHash chainhash.Hash

		// If anyone can pay isn't active, then we can use the cached
		// hashPrevOuts, otherwise we just write zeroes for the prev
		// outs.
		if hashType&SigHashAnyOneCanPay == 0 {
			_, _ = w.Write(sigHashes.HashPrevOutsV0[:])
		} else {
			_, _ = w.Write(zeroHash[:])
		}

		// If the sighash isn't anyone can pay, single, or none, the
		// use the cached hash sequences, otherwise write all zeroes
		// for the hashSequence.
		if hashType&SigHashAnyOneCanPay == 0 &&
			hashType&sigHashMask != SigHashSingle &&
			hashType&sigHashMask != SigHashNone {

			_, _ = w.Write(sigHashes.HashSequenceV0[:])
		} else {
			_, _ = w.Write(zeroHash[:])
		}

		txIn := tx.TxIn[idx]

		// Next, write the outpoint being spent.
		_, _ = w.Write(txIn.PreviousOutPoint.Hash[:])
		var bIndex [4]byte
		binary.LittleEndian.PutUint32(
			bIndex[:], txIn.PreviousOutPoint.Index,
		)
		_, _ = w.Write(bIndex[:])

		if isWitnessPubKeyHashScript(subScript) {
			// The script code for a p2wkh is a length prefix
			// varint for the next 25 bytes, followed by a
			// re-creation of the original p2pkh pk script.
			_, _ = w.Write([]byte{0x19})
			_, _ = w.Write([]byte{OP_DUP})
			_, _ = w.Write([]byte{OP_HASH160})
			_, _ = w.Write([]byte{OP_DATA_20})
			_, _ = w.Write(extractWitnessPubKeyHash(subScript))
			_, _ = w.Write([]byte{OP_EQUALVERIFY})
			_, _ = w.Write([]byte{OP_CHECKSIG})
		} else {
			// For p2wsh outputs, and future outputs, the script
			// code is the original script, with all code
			// separators removed, serialized with a var int length
			// prefix.
			_ = wire.WriteVarBytes(w, 0, subScript)
		}

		// Next, add the input amount, and sequence number of the input
		// being signed.
		binary.LittleEndian.PutUint64(scratch[:], uint64(amt))
		_, _ = w.Write(scratch[:])
		binary.LittleEndian.PutUint32(scratch[:], txIn.Sequence)
		_, _ = w.Write(scratch[:4])

		// If the current signature mode isn't single, or none, then we
		// can re-use the pre-generated hashoutputs sighash fragment.
		// Otherwise, we'll serialize and add only the target output
		// index to the signature pre-image.
		if hashType&sigHashMask != SigHashSingle &&
			hashType&sigHashMask != SigHashNone {

			_, _ = w.Write(sigHashes.HashOutputsV0[:])
		} else if hashType&sigHashMask == SigHashSingle &&
			idx < len(tx.TxOut) {

			h := chainhash.DoubleHashRaw(func(tw io.Writer) error {
				_ = wire.WriteTxOut(tw, 0, 0, tx.TxOut[idx])
				return nil
			})
			_, _ = w.Write(h[:])
		} else {
			_, _ = w.Write(zeroHash[:])
		}

		// Finally, write out the transaction's locktime, and the sig
		// hash type.
		binary.LittleEndian.PutUint32(scratch[:], tx.LockTime)
		_, _ = w.Write(scratch[:4])
		binary.LittleEndian.PutUint32(scratch[:], uint32(hashType))
		_, _ = w.Write(scratch[:4])

		return nil
	})

	return sigHashBytes[:], nil
}

func refDigestExtensions(t *taprootSigHashOptions, w io.Writer) error {
	switch t.extFlag {
	// The base extension, used for tapscript keypath spends doesn't modify
	// the digest at all.
	case baseSigHashExtFlag:
		return nil

	// The tapscript base leaf version extension adds the leaf hash, key
	// version, and code separator position to the final digest.
	case tapscriptSighashExtFlag:
		if _, err := w.Write(t.tapLeafHash); err != nil {
			return err
		}
		if _, err := w.Write([]byte{t.keyVersion}); err != nil {
			return err
		}
		err := binary.Write(w, binary.LittleEndian, t.codeSepPos)
		if err != nil {
			return err
		}
	}

	return nil
}

func refTaprootSignatureHash(sigHashes *TxSigHashes, hType SigHashType,
	tx *wire.MsgTx, idx int,
	prevOutFetcher PrevOutputFetcher,
	sigHashOpts ...TaprootSigHashOption) ([]byte, error) {

	opts := defaultTaprootSighashOptions()
	for _, sigHashOpt := range sigHashOpts {
		sigHashOpt(opts)
	}

	// If a valid sighash type isn't passed in, then we'll exit early.
	if !isValidTaprootSigHash(hType) {
		// TODO(roasbeef): use actual errr here
		return nil, fmt.Errorf("invalid taproot sighash type: %v", hType)
	}

	// As a sanity check, ensure the passed input index for the transaction
	// is valid.
	if idx > len(tx.TxIn)-1 {
		return nil, fmt.Errorf("idx %d but %d txins", idx, len(tx.TxIn))
	}

	// We'll utilize this buffer throughout to incrementally calculate
	// the signature hash for this transaction.
	var sigMsg bytes.Buffer

	// The final sighash always has a value of 0x00 prepended to it, which
	// is called the sighash epoch.
	sigMsg.WriteByte(0x00)

	// First, we write the hash type encoded as a single byte.
	if err := sigMsg.WriteByte(byte(hType)); err != nil {
		return nil, err
	}

	// Next we'll write out the transaction specific data which binds the
	// outer context of the sighash.
	err := binary.Write(&sigMsg, binary.LittleEndian, tx.Version)
	if err != nil {
		return nil, err
	}
	err = binary.Write(&sigMsg, binary.LittleEndian, tx.LockTime)
	if err != nil {
		return nil, err
	}

	// If sighash isn't anyone can pay, then we'll include all the
	// pre-computed midstate digests in the sighash.
	if hType&SigHashAnyOneCanPay != SigHashAnyOneCanPay {
		sigMsg.Write(sigHashes.HashPrevOutsV1[:])
		sigMsg.Write(sigHashes.HashInputAmountsV1[:])
		sigMsg.Write(sigHashes.HashInputScriptsV1[:])
		sigMsg.Write(sigHashes.HashSequenceV1[:])
	}

	// If this is sighash all, or its taproot alias (sighash default),
	// then we'll also include the pre-computed digest of all the outputs
	// of the transaction.
	if hType&SigHashSingle != SigHashSingle &&
		hType&SigHashSingle != SigHashNone {

		sigMsg.Write(sigHashes.HashOutputsV1[:])
	}

	// Next, we'll write out the relevant information for this specific
	// input.
	//
	// The spend type is computed as the (ext_flag*2) + annex_present. We
	// use this to bind the extension flag (that BIP 342 uses), as well as
	// the annex if its present.
	input := tx.TxIn[idx]
	witnessHasAnnex := opts.annexHash != nil
	spendType := byte(opts.extFlag) * 2
	if witnessHasAnnex {
		spendType += 1
	}

	if err := sigMsg.WriteByte(spendType); err != nil {
		return nil, err
	}

	// If anyone can pay is active, then we'll write out just the specific
	// information about this input, given we skipped writing all the
	// information of all the inputs above.
	if hType&SigHashAnyOneCanPay == SigHashAnyOneCanPay {
		// We'll start out with writing this input specific information by
		// first writing the entire previous output.
		err = wire.WriteOutPoint(&sigMsg, 0, 0, &input.PreviousOutPoint)
		if err != nil {
			return nil, err
		}

		// Next, we'll write out the previous output (amt+script) being
		// spent itself.
		prevOut := prevOutFetcher.FetchPrevOutput(input.PreviousOutPoint)
		if err := wire.WriteTxOut(&sigMsg, 0, 0, prevOut); err != nil {
			return nil, err
		}

		// Finally, we'll write out the input sequence itself.
		err = binary.Write(&sigMsg, binary.LittleEndian, input.Sequence)
		if err != nil {
			return nil, err
		}
	} else {
		err := binary.Write(&sigMsg, binary.LittleEndian, uint32(idx))
		if err != nil {
			return nil, err
		}
	}

	// Now that we have the input specific information written, we'll
	// include the anex, if we have it.
	if witnessHasAnnex {
		sigMsg.Write(opts.annexHash)
	}

	// Finally, if this is sighash single, then we'll write out the
	// information for this given output.
	if hType&sigHashMask == SigHashSingle {
		// If this output doesn't exist, then we'll return with an error
		// here as this is an invalid sighash type for this input.
		if idx >= len(tx.TxOut) {
			// TODO(roasbeef): real error here
			return nil, fmt.Errorf("invalid sighash type for input")
		}

		// Now that we know this is a valid sighash input combination,
		// we'll write out the information specific to this input.
		// We'll write the wire serialization of the output and compute
		// the sha256 in a single step.
		shaWriter := sha256.New()
		txOut := tx.TxOut[idx]
		if err := wire.WriteTxOut(shaWriter, 0, 0, txOut); err != nil {
			return nil, err
		}

		// With the digest obtained, we'll write this out into our
		// signature message.
		if _, err := sigMsg.Write(shaWriter.Sum(nil)); err != nil {
			return nil, err
		}
	}

	// Now that we've written out all the base information, we'll write any
	// message extensions (if they exist).
	if err := refDigestExtensions(opts, &sigMsg); err != nil {
		return nil, err
	}

	// The final sighash is computed as: hash_TagSigHash(0x00 || sigMsg).
	// We wrote the 0x00 above so we don't need to append here and incur
	// extra allocations.
	sigHash := chainhash.TaggedHash(chainhash.TagTapSighash, sigMsg.Bytes())
	return sigHash[:], nil
}

// TestWitnessSignatureHashReference compares the signature hashes since SegWit, and
// the hashes that they share, for all kinds of hash types and script sizes.
func TestWitnessSignatureHashReference(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 4))
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}

		return b
	}
	size := func() int {
		switch rng.IntN(12) {
		case 0:
			return 0
		case 1:
			return 240 + rng.IntN(300)
		case 2:
			return 65530 + rng.IntN(10)
		default:
			return rng.IntN(60)
		}
	}
	for i := range 5000 {
		tx := wire.NewMsgTx(int32(rng.Uint32()))
		tx.LockTime = rng.Uint32()
		numIn, numOut := 1+rng.IntN(20), rng.IntN(20)
		if i%200 == 0 {
			numIn, numOut = 250+rng.IntN(6), 250+rng.IntN(6)
		}
		coins := NewMultiPrevOutFetcher(nil)
		for range numIn {
			in := wire.NewTxIn(
				&wire.OutPoint{Index: rng.Uint32()}, nil, nil,
			)
			copy(in.PreviousOutPoint.Hash[:], random(32))
			in.Sequence = rng.Uint32()
			tx.AddTxIn(in)

			script := random(size())
			if rng.IntN(2) == 0 {
				script = append([]byte{OP_1, 32}, random(32)...)
			}
			coins.AddPrevOut(in.PreviousOutPoint, wire.NewTxOut(
				int64(rng.Uint64()), script,
			))
		}
		for range numOut {
			tx.AddTxOut(wire.NewTxOut(
				int64(rng.Uint64()), random(size()),
			))
		}

		require.Equal(t, refHashPrevOuts(tx), calcHashPrevOuts(tx))
		require.Equal(t, refHashSequence(tx), calcHashSequence(tx))
		require.Equal(t, refHashOutputs(tx), calcHashOutputs(tx))
		require.Equal(t, refHashInputAmounts(tx, coins),
			calcHashInputAmounts(tx, coins))
		require.Equal(t, refHashInputScripts(tx, coins),
			calcHashInputScripts(tx, coins))

		// The hashes that this tx doesn't need are zero, so take ones
		// that differ from each other.
		var sigHashes TxSigHashes
		for _, hash := range []*chainhash.Hash{
			&sigHashes.HashPrevOutsV0, &sigHashes.HashSequenceV0,
			&sigHashes.HashOutputsV0, &sigHashes.HashPrevOutsV1,
			&sigHashes.HashSequenceV1, &sigHashes.HashOutputsV1,
			&sigHashes.HashInputScriptsV1,
			&sigHashes.HashInputAmountsV1,
		} {
			copy(hash[:], random(32))
		}
		idx, amount := rng.IntN(numIn), int64(rng.Uint64())
		script := random(size())
		if rng.IntN(3) == 0 {
			script = append([]byte{OP_0, 20}, random(20)...)
		}
		var opts []TaprootSigHashOption
		if rng.IntN(2) == 0 {
			opts = append(opts, WithAnnex(random(size())))
		}
		if rng.IntN(2) == 0 {
			opts = append(opts, WithBaseTapscriptVersion(
				rng.Uint32(), random(32),
			))
		}
		for _, hashType := range []SigHashType{
			0, SigHashAll, SigHashNone, SigHashSingle, 4, 0x1f, 0x22,
			0x43, 0x80, 0x81, 0x82, 0x83, 0x84,
		} {
			want, err := refTaprootSignatureHash(
				&sigHashes, hashType, tx, idx, coins, opts...,
			)
			got, gotErr := calcTaprootSignatureHashRaw(
				&sigHashes, hashType, tx, idx, coins, opts...,
			)
			require.Equal(t, err, gotErr)
			require.Equal(t, want, got)

			hashType |= SigHashType(rng.Uint32() & 0xffffff00)
			want, err = refWitnessSignatureHash(
				script, &sigHashes, hashType, tx, idx, amount,
			)
			require.NoError(t, err)
			got, err = calcWitnessSignatureHashRaw(
				script, &sigHashes, hashType, tx, idx, amount,
			)
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
	}
}
