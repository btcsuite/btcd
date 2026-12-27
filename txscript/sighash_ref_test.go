package txscript

import (
	"encoding/binary"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// shallowCopyTx creates a shallow copy of the transaction for use when
// calculating the signature hash.  It is used over the Copy method on the
// transaction itself since that is a deep copy and therefore does more work and
// allocates much more space than needed.
func shallowCopyTx(tx *wire.MsgTx) wire.MsgTx {
	// As an additional memory optimization, use contiguous backing arrays
	// for the copied inputs and outputs and point the final slice of
	// pointers into the contiguous arrays.  This avoids a lot of small
	// allocations.
	txCopy := wire.MsgTx{
		Version:  tx.Version,
		TxIn:     make([]*wire.TxIn, len(tx.TxIn)),
		TxOut:    make([]*wire.TxOut, len(tx.TxOut)),
		LockTime: tx.LockTime,
	}
	txIns := make([]wire.TxIn, len(tx.TxIn))
	for i, oldTxIn := range tx.TxIn {
		txIns[i] = *oldTxIn
		txCopy.TxIn[i] = &txIns[i]
	}
	txOuts := make([]wire.TxOut, len(tx.TxOut))
	for i, oldTxOut := range tx.TxOut {
		txOuts[i] = *oldTxOut
		txCopy.TxOut[i] = &txOuts[i]
	}
	return txCopy
}

// refSignatureHash is the plain way: it modifies a copy of the transaction. It computes the signature hash for the specified input of the
// target transaction observing the desired signature hash type.
func refSignatureHash(sigScript []byte, hashType SigHashType, tx *wire.MsgTx, idx int) []byte {
	// The SigHashSingle signature type signs only the corresponding input
	// and output (the output with the same index number as the input).
	//
	// Since transactions can have more inputs than outputs, this means it
	// is improper to use SigHashSingle on input indices that don't have a
	// corresponding output.
	//
	// A bug in the original Satoshi client implementation means specifying
	// an index that is out of range results in a signature hash of 1 (as a
	// uint256 little endian).  The original intent appeared to be to
	// indicate failure, but unfortunately, it was never checked and thus is
	// treated as the actual signature hash.  This buggy behavior is now
	// part of the consensus and a hard fork would be required to fix it.
	//
	// Due to this, care must be taken by software that creates transactions
	// which make use of SigHashSingle because it can lead to an extremely
	// dangerous situation where the invalid inputs will end up signing a
	// hash of 1.  This in turn presents an opportunity for attackers to
	// cleverly construct transactions which can steal those coins provided
	// they can reuse signatures.
	if hashType&sigHashMask == SigHashSingle && idx >= len(tx.TxOut) {
		var hash chainhash.Hash
		hash[0] = 0x01
		return hash[:]
	}

	// Remove all instances of OP_CODESEPARATOR from the script.
	sigScript = removeOpcodeRaw(sigScript, OP_CODESEPARATOR)

	// Make a shallow copy of the transaction, zeroing out the script for
	// all inputs that are not currently being processed.
	txCopy := shallowCopyTx(tx)
	for i := range txCopy.TxIn {
		if i == idx {
			txCopy.TxIn[idx].SignatureScript = sigScript
		} else {
			txCopy.TxIn[i].SignatureScript = nil
		}
	}

	switch hashType & sigHashMask {
	case SigHashNone:
		txCopy.TxOut = txCopy.TxOut[0:0] // Empty slice.
		for i := range txCopy.TxIn {
			if i != idx {
				txCopy.TxIn[i].Sequence = 0
			}
		}

	case SigHashSingle:
		// Resize output array to up to and including requested index.
		txCopy.TxOut = txCopy.TxOut[:idx+1]

		// All but current output get zeroed out.
		for i := 0; i < idx; i++ {
			txCopy.TxOut[i].Value = -1
			txCopy.TxOut[i].PkScript = nil
		}

		// Sequence on all other inputs is 0, too.
		for i := range txCopy.TxIn {
			if i != idx {
				txCopy.TxIn[i].Sequence = 0
			}
		}

	default:
		// Consensus treats undefined hashtypes like normal SigHashAll
		// for purposes of hash generation.
		fallthrough
	case SigHashOld:
		fallthrough
	case SigHashAll:
		// Nothing special here.
	}
	if hashType&SigHashAnyOneCanPay != 0 {
		txCopy.TxIn = txCopy.TxIn[idx : idx+1]
	}

	// The final hash is the double sha256 of both the serialized modified
	// transaction and the hash type (encoded as a 4-byte little-endian
	// value) appended.
	sigHashBytes := chainhash.DoubleHashRaw(func(w io.Writer) error {
		if err := txCopy.SerializeNoWitness(w); err != nil {
			return err
		}
		err := binary.Write(w, binary.LittleEndian, hashType)
		if err != nil {
			return err
		}
		return nil
	})

	return sigHashBytes[:]
}

// TestSignatureHashReference compares the signature hash with the one of a
// modified copy, for all kinds of hash types and for sizes around the buffer's.
func TestSignatureHashReference(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(1, 2))
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}

		return b
	}
	size := func() int {
		switch rng.IntN(8) {
		case 0:
			return 0
		case 1:
			return 240 + rng.IntN(30)
		case 2:
			return 380 + rng.IntN(200)
		case 3:
			return 65530 + rng.IntN(10)
		default:
			return rng.IntN(120)
		}
	}
	hashTypes := []SigHashType{
		0, SigHashAll, SigHashNone, SigHashSingle, 4, 0x1f, 0x22, 0x43,
	}
	for range 20000 {
		tx := wire.NewMsgTx(int32(rng.Uint32()))
		tx.LockTime = rng.Uint32()
		numIn, numOut := 1+rng.IntN(20), rng.IntN(20)
		if rng.IntN(200) == 0 {
			numIn, numOut = 250+rng.IntN(6), 250+rng.IntN(6)
		}
		for range numIn {
			in := wire.NewTxIn(
				&wire.OutPoint{Index: rng.Uint32()}, random(3), nil,
			)
			copy(in.PreviousOutPoint.Hash[:], random(32))
			in.Sequence = rng.Uint32()
			tx.AddTxIn(in)
		}
		for range numOut {
			n := rng.IntN(40)
			if rng.IntN(20) == 0 {
				n = size()
			}
			tx.AddTxOut(wire.NewTxOut(int64(rng.Uint64()), random(n)))
		}
		script, idx := random(size()), rng.IntN(numIn)
		before := tx.TxHash()
		for _, hashType := range hashTypes {
			hashType |= SigHashType(rng.IntN(2)) * SigHashAnyOneCanPay
			hashType |= SigHashType(rng.Uint32() & 0xffffff00)
			require.Equal(
				t, refSignatureHash(script, hashType, tx, idx),
				calcSignatureHash(script, hashType, tx, idx),
			)
		}
		require.Equal(t, before, tx.TxHash())
	}
}

// BenchmarkSignatureHash measures both ways for a small and a large transaction.
func BenchmarkSignatureHash(b *testing.B) {
	for _, bench := range []struct {
		name  string
		numIn int
	}{{"2 inputs", 2}, {"200 inputs", 200}} {
		tx := wire.NewMsgTx(1)
		for range bench.numIn {
			tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
		}
		tx.AddTxOut(wire.NewTxOut(1, make([]byte, 25)))
		tx.AddTxOut(wire.NewTxOut(1, make([]byte, 25)))
		script := make([]byte, 25)
		b.Run(bench.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				calcSignatureHash(script, SigHashAll, tx, 1)
			}
		})
		b.Run(bench.name+" copy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				refSignatureHash(script, SigHashAll, tx, 1)
			}
		})
	}
}
