// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wire

import (
	"bytes"
	"io"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

// parsedTestBlock returns a block with and without witnesses, and its bytes. It
// is large enough to be read in several chunks.
func parsedTestBlock(t *testing.T) (*MsgBlock, []byte) {
	block := &MsgBlock{Header: blockOne.Header}
	for i := range 40 {
		tx := NewMsgTx(2)
		in := NewTxIn(&OutPoint{Index: uint32(i)}, []byte{1, 2}, nil)
		if i%2 == 1 {
			item := bytes.Repeat([]byte{byte(i)}, 70)
			in.Witness = TxWitness{item}
		}
		tx.AddTxIn(in)
		script := bytes.Repeat([]byte{byte(i)}, i*100)
		tx.AddTxOut(NewTxOut(int64(i), script))
		require.NoError(t, block.AddTransaction(tx))
	}
	var buf bytes.Buffer
	require.NoError(t, block.Serialize(&buf))

	return block, buf.Bytes()
}

// TestReadMessageParsingBlocks checks that a parsed block has the same content
// as a decoded one, shares the memory of the payload, and that other messages
// are as usual.
func TestReadMessageParsingBlocks(t *testing.T) {
	block, raw := parsedTestBlock(t)

	var wire bytes.Buffer
	_, err := WriteMessageWithEncodingN(
		&wire, block, ProtocolVersion, MainNet, WitnessEncoding,
	)
	require.NoError(t, err)
	_, err = WriteMessageN(&wire, NewMsgPing(7), ProtocolVersion, MainNet)
	require.NoError(t, err)

	// A reader that returns little at a time.
	r := iotest.HalfReader(&wire)
	n, msg, payload, err := ReadMessageParsingBlocksN(
		r, ProtocolVersion, MainNet, WitnessEncoding,
	)
	require.NoError(t, err)
	require.Equal(t, MessageHeaderSize+len(raw), n)
	require.Equal(t, raw, payload)
	parsed := msg.(*MsgParsedBlock).Block
	require.Equal(t, CmdBlock, msg.Command())
	require.Equal(t, block.BlockHash(), parsed.BlockHash())
	var again bytes.Buffer
	require.NoError(t, parsed.Serialize(&again))
	require.Equal(t, raw, again.Bytes())
	require.Same(t, &payload[0], &parsed.Raw[0])

	_, msg, _, err = ReadMessageParsingBlocksN(
		r, ProtocolVersion, MainNet, WitnessEncoding,
	)
	require.NoError(t, err)
	require.Equal(t, uint64(7), msg.(*MsgPing).Nonce)

	// Version 2 messages have the block in their plaintext.
	plaintext := append([]byte{2}, raw...)
	msg, payload, err = ReadV2MessageParsingBlocks(
		plaintext, ProtocolVersion, WitnessEncoding,
	)
	require.NoError(t, err)
	require.Equal(t, raw, payload)
	require.Equal(t, block.BlockHash(),
		msg.(*MsgParsedBlock).Block.BlockHash())

	// Bytes after the block are refused, as when it is decoded.
	_, _, err = ReadV2MessageParsingBlocks(
		append(plaintext, 0), ProtocolVersion, WitnessEncoding,
	)
	require.Error(t, err)
}

// TestReadBytesStream checks that readBytes collects a stream of any length,
// and that a result is not changed by a later read, which uses the same chunks.
func TestReadBytesStream(t *testing.T) {
	var kept, want [][]byte
	sizes := []int{1, 4095, 4096, 4097, 12288, 70000, 1 << 20, 3 << 20}
	for i, n := range sizes {
		data := bytes.Repeat([]byte{byte(i + 1)}, n)
		got, err := readBytes(iotest.HalfReader(struct{ io.Reader }{
			bytes.NewReader(data),
		}), uint64(n))
		require.NoError(t, err)
		require.Len(t, got, n)
		kept, want = append(kept, got), append(want, data)

		// A stream that ends early gives what there was.
		got, err = readBytes(struct{ io.Reader }{
			bytes.NewReader(data),
		}, uint64(n+1))
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Equal(t, data, got)
	}
	require.Equal(t, want, kept)
}
