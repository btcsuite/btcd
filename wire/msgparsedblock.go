// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wire

import (
	"bytes"
	"io"
)

// MsgParsedBlock is a block message that was parsed without copying from its
// payload, see ParsedBlock. ReadMessageParsingBlocksN returns it in place of a
// MsgBlock. That takes a few allocations for a whole block, where decoding into
// a MsgBlock takes several for every transaction, but any part of the block
// keeps the whole payload alive.
type MsgParsedBlock struct {
	Block *ParsedBlock
}

// BtcDecode parses the rest of r as a block. If r is a *bytes.Buffer, the block
// shares its memory. The encoding of each transaction says whether it has a
// witness, so the encoding argument is ignored.
//
// This is part of the Message interface implementation.
func (m *MsgParsedBlock) BtcDecode(r io.Reader, _ uint32,
	_ MessageEncoding) error {

	var raw []byte
	if buf, ok := r.(*bytes.Buffer); ok {
		raw = buf.Next(buf.Len())
	} else {
		var err error
		raw, err = io.ReadAll(io.LimitReader(r, MaxBlockPayload+1))
		if err != nil {
			return err
		}
	}

	block, err := ParseBlock(raw[:len(raw):len(raw)])
	if err != nil {
		return err
	}
	m.Block = block

	return nil
}

// BtcEncode encodes the block like MsgBlock does.
//
// This is part of the Message interface implementation.
func (m *MsgParsedBlock) BtcEncode(w io.Writer, pver uint32,
	enc MessageEncoding) error {

	return m.Block.BtcEncode(w, pver, enc)
}

// Command returns the protocol command string of a block.
//
// This is part of the Message interface implementation.
func (m *MsgParsedBlock) Command() string {
	return CmdBlock
}

// MaxPayloadLength returns the maximum length of a block message.
//
// This is part of the Message interface implementation.
func (m *MsgParsedBlock) MaxPayloadLength(uint32) uint32 {
	return MaxBlockPayload
}

// newMessageParsingBlocks is like makeEmptyMessage, but a block is parsed
// without copying.
func newMessageParsingBlocks(command string) (Message, error) {
	if command == CmdBlock {
		return &MsgParsedBlock{}, nil
	}

	return makeEmptyMessage(command)
}

// ReadMessageParsingBlocksN is like ReadMessageWithEncodingN, but it returns a
// block as a *MsgParsedBlock. The parts of that block are parts of the returned
// payload, so nothing may change it while the block is in use.
func ReadMessageParsingBlocksN(r io.Reader, pver uint32, btcnet BitcoinNet,
	enc MessageEncoding) (int, Message, []byte, error) {

	n, hdr, err := readMessageHeader(r)
	if err != nil {
		return n, nil, nil, err
	}

	return readMessageWithEncodingNInternal(
		r, pver, hdr, btcnet, enc, n, newMessageParsingBlocks,
	)
}

// ReadV2MessageParsingBlocks is like ReadV2MessageN, but it returns a block as
// a *MsgParsedBlock, whose parts are parts of plaintext.
func ReadV2MessageParsingBlocks(plaintext []byte, pver uint32,
	enc MessageEncoding) (Message, []byte, error) {

	return readV2Message(plaintext, pver, enc, newMessageParsingBlocks)
}
