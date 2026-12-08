// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"testing"
	"testing/quick"

	"github.com/stretchr/testify/require"
)

// TestParseP2MRControlBlockInvalid checks every way a P2MR control block can
// be malformed.
func TestParseP2MRControlBlockInvalid(t *testing.T) {
	t.Parallel()

	node := bytes.Repeat([]byte{0xab}, ControlBlockNodeSize)
	withPath := func(controlByte byte, nodes int) []byte {
		cb := []byte{controlByte}
		for i := 0; i < nodes; i++ {
			cb = append(cb, node...)
		}
		return cb
	}

	tests := []struct {
		name string
		cb   []byte
		code ErrorCode
	}{{
		name: "empty",
		cb:   []byte{},
		code: ErrControlBlockTooSmall,
	}, {
		name: "path of 1 byte",
		cb:   []byte{0xc1, 0x00},
		code: ErrControlBlockInvalidLength,
	}, {
		// BIP-360 vector p2mr_spend_control_block_bad_length.
		name: "34 bytes",
		cb:   append(withPath(0xc1, 1), 0x00),
		code: ErrControlBlockInvalidLength,
	}, {
		name: "33 bytes, a taproot sized control block",
		cb:   append(withPath(0xc1, 1)[:1], make([]byte, 31)...),
		code: ErrControlBlockInvalidLength,
	}, {
		// BIP-360 vector p2mr_spend_control_block_too_deep.
		name: "depth 129",
		cb:   withPath(0xc1, ControlBlockMaxNodeCount+1),
		code: ErrControlBlockTooLarge,
	}, {
		// BIP-360 vector p2mr_spend_control_byte_low_bit_zero.
		name: "low bit zero, leaf version 0xc0",
		cb:   withPath(0xc0, 1),
		code: ErrP2MRControlBlockParity,
	}, {
		// Q1 in NOTES.md: the low bit must be 1 for every leaf
		// version, not only 0xc0.
		name: "low bit zero, unknown leaf version 0xfa",
		cb:   withPath(0xfa, 1),
		code: ErrP2MRControlBlockParity,
	}, {
		name: "low bit zero, depth zero",
		cb:   []byte{0xc0},
		code: ErrP2MRControlBlockParity,
	}}

	for _, test := range tests {
		cb, err := ParseP2MRControlBlock(test.cb)
		require.Nil(t, cb, test.name)
		require.True(t, IsErrorCode(err, test.code),
			"%s: got %v, want %v", test.name, err, test.code)
	}
}

// TestParseP2MRControlBlockValid checks the boundary sizes and every leaf
// version.
func TestParseP2MRControlBlockValid(t *testing.T) {
	t.Parallel()

	for _, depth := range []int{0, 1, 2, ControlBlockMaxNodeCount} {
		raw := append(
			[]byte{0xc1},
			make([]byte, depth*ControlBlockNodeSize)...,
		)
		cb, err := ParseP2MRControlBlock(raw)
		require.NoError(t, err, "depth %d", depth)
		require.Equal(t, depth, cb.Depth())
		require.Equal(t, BaseLeafVersion, cb.LeafVersion)
		require.Equal(t, raw, cb.ToBytes())
	}

	// Every control byte with its low bit set parses, and the leaf version
	// is the byte without that bit.
	for b := 1; b < 256; b += 2 {
		cb, err := ParseP2MRControlBlock([]byte{byte(b)})
		require.NoError(t, err)
		require.Equal(t, TapscriptLeafVersion(b&^1), cb.LeafVersion)
	}

	// The parsed Merkle path must not alias the input.
	raw := append([]byte{0xc1}, bytes.Repeat([]byte{0x01}, 32)...)
	cb, err := ParseP2MRControlBlock(raw)
	require.NoError(t, err)
	raw[1] = 0xff
	require.Equal(t, byte(0x01), cb.InclusionProof[0])
}

// TestP2MRControlBlockToBytes checks that ToBytes always sets the low bit and
// never leaks a set low bit of LeafVersion into the leaf version bits.
func TestP2MRControlBlockToBytes(t *testing.T) {
	t.Parallel()

	roundTrip := func(leafVersion uint8, nodes []byte) bool {
		// Trim the path to a whole number of nodes within the limit.
		n := len(nodes) / ControlBlockNodeSize
		if n > ControlBlockMaxNodeCount {
			n = ControlBlockMaxNodeCount
		}
		proof := nodes[:n*ControlBlockNodeSize]

		cb := P2MRControlBlock{
			LeafVersion:    TapscriptLeafVersion(leafVersion),
			InclusionProof: proof,
		}
		raw := cb.ToBytes()
		if raw[0] != leafVersion|0x01 {
			return false
		}

		parsed, err := ParseP2MRControlBlock(raw)
		if err != nil {
			return false
		}

		return parsed.LeafVersion == TapscriptLeafVersion(leafVersion&^1) &&
			bytes.Equal(parsed.InclusionProof, proof) &&
			bytes.Equal(parsed.ToBytes(), raw)
	}

	require.NoError(t, quick.Check(roundTrip, nil))
}

// TestVerifyP2MRLeafCommitment checks that the commitment check fails when
// the script, the path or the witness program changes.
func TestVerifyP2MRLeafCommitment(t *testing.T) {
	t.Parallel()

	leafA := NewBaseTapLeaf([]byte{OP_TRUE})
	leafB := NewBaseTapLeaf([]byte{OP_2})
	root := NewTapBranch(leafA, leafB).TapHash()
	hashB := leafB.TapHash()

	cb := &P2MRControlBlock{
		LeafVersion:    BaseLeafVersion,
		InclusionProof: hashB[:],
	}
	require.NoError(t, VerifyP2MRLeafCommitment(cb, root[:], leafA.Script))

	// Another script.
	err := VerifyP2MRLeafCommitment(cb, root[:], []byte{OP_3})
	require.True(t, IsErrorCode(err, ErrWitnessProgramMismatch), "%v", err)

	// Another leaf version for the same script.
	cbVersion := *cb
	cbVersion.LeafVersion = 0xc2
	err = VerifyP2MRLeafCommitment(&cbVersion, root[:], leafA.Script)
	require.True(t, IsErrorCode(err, ErrWitnessProgramMismatch), "%v", err)

	// A tampered Merkle path.
	tampered := append([]byte(nil), hashB[:]...)
	tampered[0] ^= 0x01
	cbTampered := &P2MRControlBlock{
		LeafVersion: BaseLeafVersion, InclusionProof: tampered,
	}
	err = VerifyP2MRLeafCommitment(cbTampered, root[:], leafA.Script)
	require.True(t, IsErrorCode(err, ErrWitnessProgramMismatch), "%v", err)

	// A depth-zero proof for a leaf that sits at depth one.
	cbShallow := &P2MRControlBlock{LeafVersion: BaseLeafVersion}
	err = VerifyP2MRLeafCommitment(cbShallow, root[:], leafA.Script)
	require.True(t, IsErrorCode(err, ErrWitnessProgramMismatch), "%v", err)

	// The proof is for the full tree, so the hash of the leaf alone is
	// not accepted as the witness program.
	leafHashA := leafA.TapHash()
	require.Error(t, VerifyP2MRLeafCommitment(
		cb, leafHashA[:], leafA.Script,
	))
}

// FuzzParseP2MRControlBlock checks that parsing never panics, accepts exactly
// the well-formed sizes with the low bit set, and that a parsed control block
// serializes back to its input.
func FuzzParseP2MRControlBlock(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0xc1})
	f.Add([]byte{0xc0})
	f.Add(append([]byte{0xc1}, make([]byte, 32)...))
	f.Add(append([]byte{0xfb}, make([]byte, 64)...))
	f.Add(append([]byte{0xc1}, make([]byte, 33)...))

	f.Fuzz(func(t *testing.T, raw []byte) {
		cb, err := ParseP2MRControlBlock(raw)

		wellFormed := len(raw) >= 1 &&
			len(raw) <= P2MRControlBlockMaxSize &&
			(len(raw)-1)%ControlBlockNodeSize == 0 &&
			raw[0]&0x01 == 0x01
		if wellFormed != (err == nil) {
			t.Fatalf("raw %x: well-formed %v, err %v", raw,
				wellFormed, err)
		}
		if err != nil {
			return
		}
		if !bytes.Equal(cb.ToBytes(), raw) {
			t.Fatalf("raw %x re-serialized as %x", raw, cb.ToBytes())
		}
		if cb.Depth() != (len(raw)-1)/ControlBlockNodeSize {
			t.Fatalf("raw %x: depth %d", raw, cb.Depth())
		}
	})
}
