package miniscript

import (
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/txscript/v2"
)

// maxScriptNumLen is the largest number of bytes a number may take in the
// script of an expression. It is the default limit of Core's CScriptNum, which
// Core's decoder reads the numbers with, and enough for every number BIP379
// allows, since a time lock is below 2^31 and a threshold never exceeds the
// number of its keys or subexpressions, which the size of a script keeps far
// below 2^31.
const maxScriptNumLen = 4

// scriptOp is an operation of a script as the decoder sees it, the opcode
// and, for a push, the data it pushes.
type scriptOp struct {
	op   byte
	data []byte

	// pos is the offset of the opcode in the script, for error messages.
	pos int
}

// decomposeScript splits a script into the operations the decoder reads,
// following Core's DecomposeScript (miniscript.cpp in Core e5c0f0b3eea):
//
//   - every push must be minimal, as Script builds it;
//   - OP_1 to OP_16 carry the number they push as their data;
//   - OP_CHECKSIGVERIFY, OP_CHECKMULTISIGVERIFY, OP_EQUALVERIFY and
//     OP_NUMEQUALVERIFY are split into the opcode without VERIFY followed by
//     OP_VERIFY, which is how the decoder finds the v: wrapper they stand
//     for;
//   - an OP_VERIFY right after OP_CHECKSIG, OP_CHECKMULTISIG, OP_EQUAL or
//     OP_NUMEQUAL is an error, since Script merges the two into the VERIFY
//     opcode.
//
// The operations are returned last one first, since the decoder reads the
// script from its end. Push data is not copied out of the script.
func decomposeScript(script []byte) ([]scriptOp, error) {
	var ops []scriptOp
	tokenizer := txscript.MakeScriptTokenizer(0, script)
	for pos := 0; tokenizer.Next(); pos = int(tokenizer.ByteIndex()) {
		op, data := tokenizer.Opcode(), tokenizer.Data()
		switch op {
		case txscript.OP_CHECKSIGVERIFY:
			ops = append(ops, scriptOp{
				op: txscript.OP_CHECKSIG, pos: pos,
			})
			op = txscript.OP_VERIFY

		case txscript.OP_CHECKMULTISIGVERIFY:
			ops = append(ops, scriptOp{
				op: txscript.OP_CHECKMULTISIG, pos: pos,
			})
			op = txscript.OP_VERIFY

		case txscript.OP_EQUALVERIFY:
			ops = append(ops, scriptOp{
				op: txscript.OP_EQUAL, pos: pos,
			})
			op = txscript.OP_VERIFY

		case txscript.OP_NUMEQUALVERIFY:
			ops = append(ops, scriptOp{
				op: txscript.OP_NUMEQUAL, pos: pos,
			})
			op = txscript.OP_VERIFY

		case txscript.OP_CHECKSIG, txscript.OP_CHECKMULTISIG,
			txscript.OP_EQUAL, txscript.OP_NUMEQUAL:

			next := int(tokenizer.ByteIndex())
			if next < len(script) &&
				script[next] == txscript.OP_VERIFY {

				return nil, fmt.Errorf("OP_VERIFY at byte %d "+
					"should be merged into the opcode "+
					"before it", next)
			}

		default:
			switch {
			case op >= txscript.OP_1 && op <= txscript.OP_16:
				data = []byte{byte(txscript.AsSmallInt(op))}

			case op > txscript.OP_0 &&
				op <= txscript.OP_PUSHDATA4 &&
				!isMinimalPush(op, data):

				return nil, fmt.Errorf("the push at byte %d "+
					"is not minimal", pos)
			}
		}

		ops = append(ops, scriptOp{op: op, data: data, pos: pos})
	}
	if err := tokenizer.Err(); err != nil {
		return nil, fmt.Errorf("malformed script: %w", err)
	}

	slices.Reverse(ops)

	return ops, nil
}

// isMinimalPush returns whether data is pushed with the smallest push opcode
// that can push it, which is what Script uses. It is the rule of Core's
// CheckMinimalPush (script.cpp in Core e5c0f0b3eea). op must be a push opcode
// from OP_DATA_1 to OP_PUSHDATA4.
func isMinimalPush(op byte, data []byte) bool {
	switch n := len(data); {
	case n == 0:
		// OP_0 pushes nothing.
		return false

	case n == 1 && data[0] >= 1 && data[0] <= 16:
		// OP_1 to OP_16 push these.
		return false

	case n == 1 && data[0] == 0x81:
		// OP_1NEGATE pushes -1.
		return false

	case n <= 75:
		// OP_DATA_1 to OP_DATA_75 push their own length.
		return int(op) == n

	case n <= 0xff:
		return op == txscript.OP_PUSHDATA1

	case n <= 0xffff:
		return op == txscript.OP_PUSHDATA2
	}

	return op == txscript.OP_PUSHDATA4
}

// parseScriptNumber returns the number an operation pushes, if it pushes one
// in the minimal encoding Script would use, following Core's
// ParseScriptNumber (miniscript.cpp in Core e5c0f0b3eea). decomposeScript has
// already checked that the push itself is minimal.
func parseScriptNumber(op scriptOp) (int64, bool) {
	if op.op == txscript.OP_0 {
		return 0, true
	}
	if len(op.data) == 0 {
		return 0, false
	}

	n, err := txscript.MakeScriptNum(op.data, true, maxScriptNumLen)
	if err != nil {
		return 0, false
	}

	return int64(n), true
}
