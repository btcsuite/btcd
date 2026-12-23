package miniscript

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/txscript/v2"
)

// KeySource names the public keys of a script being decoded, and finds the key
// behind the HASH160 that is all a pk_h puts in its script. Its zero value
// names every key by its hex encoding and fails on a pk_h.
type KeySource struct {
	// Name returns the identifier for a public key of the script, or an
	// error to refuse the key, which fails the decoding. It is called at
	// most once for each distinct key, with a copy of it. Two keys that
	// get the same identifier fail the decoding, since IsSane finds
	// repeated keys by their identifiers, and so does an identifier Parse
	// cannot read back. Nil names a key by its hex encoding.
	Name func(pubKey []byte) (string, error)

	// LookupPubKey returns the public key whose HASH160 is hash, or false
	// if it is unknown, which fails the decoding of its pk_h. The key is
	// named by Name like any other. Nil fails every pk_h.
	LookupPubKey func(hash []byte) ([]byte, bool)
}

// Decode decodes the script of a miniscript expression back into the
// expression, in the given script context, which is P2WSH for a witness
// script, P2TR for a Tapscript leaf and Legacy for the redeem script of a P2SH
// output. It is the reverse of Script. The script of the expression it returns
// is the one it was given, and the keys and hashes of the expression carry
// their values already, so Script and Satisfy need no ApplyVars.
//
// The expression must be sane, as Parse requires. Any other script is an
// error, and so is one that is not the exact script of an expression, since
// Decode does not try to recognize what is close to one. Where two
// expressions have the same script, Decode returns the one Bitcoin Core does,
// and_v(X,c:Y) for c:and_v(X,Y) and and_v(and_v(X,Y),Z) for
// and_v(X,and_v(Y,Z)).
//
// The decoding follows Core's FromScript (miniscript.h in Core e5c0f0b3eea),
// which takes the keys from its context the way Decode takes them from keys.
func Decode(script []byte, ctx Context, keys KeySource) (*AST, error) {
	node, err := DecodeInsane(script, ctx, keys)
	if err != nil {
		return nil, err
	}

	if err := node.IsSane(); err != nil {
		return nil, fmt.Errorf("miniscript is not sane: %w", err)
	}

	return node, nil
}

// DecodeInsane decodes a script like Decode, but without checking that the
// expression is sane, like ParseInsane. Unlike ParseInsane, it requires a valid
// top level, which IsValidTopLevel checks. The expression must be of type B, as
// a whole script has to be and as Core and rust-miniscript require of a script
// they decode, and its script must fit the size limit of the context, as Core's
// decoder requires.
func DecodeInsane(script []byte, ctx Context, keys KeySource) (*AST, error) {
	// analyze checks no op or witness limit in a context that is none of
	// the three, and the decoder would return an expression that is valid
	// in none of them.
	if ctx > Legacy {
		return nil, fmt.Errorf("cannot decode a script in an %v", ctx)
	}

	// A script larger than the context allows is not the script of any
	// valid expression, so there is no point in decoding it.
	if len(script) > ctx.maxScriptSize() {
		return nil, fmt.Errorf("the script size is %d, which is "+
			"larger than the maximum script size of %d in the %v "+
			"context", len(script), ctx.maxScriptSize(), ctx)
	}

	ops, err := decomposeScript(script)
	if err != nil {
		return nil, err
	}

	node, err := decodeScript(ops, ctx, keys)
	if err != nil {
		return nil, err
	}

	node, err = analyze(node, ctx)
	if err != nil {
		return nil, err
	}

	if err := node.IsValidTopLevel(); err != nil {
		return nil, err
	}

	return node, nil
}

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

// decodeContext says what the decoder reads next. Its values are those of
// Core's DecodeContext (miniscript.h in Core e5c0f0b3eea), which describes
// each of them, except that decodeWrap stands for the five contexts that wrap
// the last expression read, and decodeBuild for the six that build a fragment
// from the last expressions read.
type decodeContext uint8

const (
	// decodeSingle reads an expression of type B, K or V that is not an
	// and_v (SINGLE_BKV_EXPR).
	decodeSingle decodeContext = iota

	// decodeExpr reads an expression of type B, K or V (BKV_EXPR).
	decodeExpr

	// decodeW reads an expression of type W, an a: or s: wrapper (W_EXPR).
	decodeW

	// decodeMaybeAndV makes the expression just read the second argument
	// of an and_v if the script before it can end an expression
	// (MAYBE_AND_V).
	decodeMaybeAndV

	// decodeSwap reads the OP_SWAP of an s: wrapper (SWAP).
	decodeSwap

	// decodeAlt reads the OP_TOALTSTACK of an a: wrapper (ALT).
	decodeAlt

	// decodeWrap wraps the last expression read in a wrapper (CHECK,
	// DUP_IF, VERIFY, NON_ZERO and ZERO_NOTEQUAL).
	decodeWrap

	// decodeBuild builds a fragment from the last expressions read (AND_V,
	// AND_B, ANDOR, OR_B, OR_C and OR_D).
	decodeBuild

	// decodeThreshW reads the next sub expression of a thresh (THRESH_W).
	decodeThreshW

	// decodeThreshE builds a thresh from the last expressions read
	// (THRESH_E).
	decodeThreshE

	// decodeEndIf reads the start of the OP_IF block of an or_c, or_d,
	// or_i, andor, d: or j:, whose last expression was just read (ENDIF).
	decodeEndIf

	// decodeEndIfNotIf tells an or_c from an or_d (ENDIF_NOTIF).
	decodeEndIfNotIf

	// decodeEndIfElse tells an or_i from an andor (ENDIF_ELSE).
	decodeEndIfElse
)

// decodeStep is an entry of the decoder's stack of what to read next.
type decodeStep struct {
	context decodeContext

	// name is the wrapper letter of a decodeWrap step, and the fragment a
	// decodeBuild step builds.
	name string

	// n is the number of sub expressions of a thresh read so far, and k
	// its threshold.
	n int
	k int64
}

// decoder holds the state of decodeScript.
type decoder struct {
	ctx  Context
	keys KeySource

	// ops is what is left of the script to read, next operation first.
	ops []scriptOp

	// steps is the stack of what to read next, Core's to_parse.
	steps []decodeStep

	// nodes is the stack of the expressions read so far, Core's
	// constructed.
	nodes []*AST

	// names holds the identifier of each key read so far, and named the
	// key of each identifier, so that a key gets one identifier and an
	// identifier one key.
	names map[string]string
	named map[string][]byte
}

// decodeScript decodes the operations decomposeScript split a script into, to
// a tree in the shape createAST builds, for analyze to check and finish. It
// follows Core's DecodeScript (miniscript.h in Core e5c0f0b3eea), reading the
// script from its end with a stack of what to read next and a stack of the
// expressions read, and never recurses, whatever the script.
func decodeScript(ops []scriptOp, ctx Context, keys KeySource) (*AST, error) {
	d := &decoder{
		ctx:   ctx,
		keys:  keys,
		ops:   ops,
		steps: []decodeStep{{context: decodeExpr}},
		names: make(map[string]string),
		named: make(map[string][]byte),
	}
	for len(d.steps) > 0 {
		step := d.steps[len(d.steps)-1]
		d.steps = d.steps[:len(d.steps)-1]

		if err := d.do(step); err != nil {
			return nil, err
		}
	}

	if len(d.ops) > 0 {
		return nil, fmt.Errorf("the operation at byte %d and the ones "+
			"before it are not part of the expression",
			d.ops[0].pos)
	}
	if len(d.nodes) != 1 {
		return nil, fmt.Errorf("decoded %d expressions instead of one",
			len(d.nodes))
	}

	return d.nodes[0], nil
}

// push adds steps to the stack of what to read next, the last one to be read
// first.
func (d *decoder) push(steps ...decodeStep) {
	d.steps = append(d.steps, steps...)
}

// next returns whether the next operation to read is op.
func (d *decoder) next(op byte) bool {
	return len(d.ops) > 0 && d.ops[0].op == op
}

// errEnd is the error for a script that starts where the decoder still expects
// the start of an expression.
var errEnd = errors.New("the script starts in the middle of an expression")

// do carries out a step of the decoding.
func (d *decoder) do(step decodeStep) error {
	switch step.context {
	case decodeSingle:
		return d.single()

	case decodeExpr:
		d.push(
			decodeStep{context: decodeMaybeAndV},
			decodeStep{context: decodeSingle},
		)

	case decodeW:
		if len(d.ops) == 0 {
			return errEnd
		}
		if d.next(txscript.OP_FROMALTSTACK) {
			d.ops = d.ops[1:]
			d.push(decodeStep{context: decodeAlt})
		} else {
			d.push(decodeStep{context: decodeSwap})
		}
		d.push(decodeStep{context: decodeExpr})

	case decodeMaybeAndV:
		// None of these opcodes ends an expression, so none of them can
		// end the first argument of an and_v either.
		if len(d.ops) == 0 {
			return nil
		}
		switch d.ops[0].op {
		case txscript.OP_IF, txscript.OP_ELSE, txscript.OP_NOTIF,
			txscript.OP_TOALTSTACK, txscript.OP_SWAP:

			return nil
		}
		d.push(
			decodeStep{context: decodeBuild, name: f_and_v},
			decodeStep{context: decodeExpr},
		)

	case decodeSwap:
		if !d.next(txscript.OP_SWAP) {
			return d.unexpected("the OP_SWAP of an s: wrapper")
		}
		d.ops = d.ops[1:]
		return d.wrap(f_wrap_s)

	case decodeAlt:
		if !d.next(txscript.OP_TOALTSTACK) {
			return d.unexpected("the OP_TOALTSTACK of an " +
				"a: wrapper")
		}
		d.ops = d.ops[1:]
		return d.wrap(f_wrap_a)

	case decodeWrap:
		return d.wrap(step.name)

	case decodeBuild:
		return d.build(step.name)

	case decodeThreshW:
		if len(d.ops) == 0 {
			return errEnd
		}
		if d.next(txscript.OP_ADD) {
			d.ops = d.ops[1:]
			d.push(
				decodeStep{
					context: decodeThreshW,
					n:       step.n + 1,
					k:       step.k,
				},
				decodeStep{context: decodeW},
			)
		} else {
			d.push(
				decodeStep{
					context: decodeThreshE,
					n:       step.n + 1,
					k:       step.k,
				},
				decodeStep{context: decodeSingle},
			)
		}

	case decodeThreshE:
		subs, err := d.pop(step.n)
		if err != nil {
			return err
		}
		d.add(f_thresh, append([]*AST{d.number(step.k)}, subs...)...)

	case decodeEndIf:
		in := d.ops
		switch {
		case len(in) == 0:
			return errEnd

		case in[0].op == txscript.OP_ELSE:
			d.ops = d.ops[1:]
			d.push(
				decodeStep{context: decodeEndIfElse},
				decodeStep{context: decodeExpr},
			)

		case in[0].op == txscript.OP_IF && len(in) >= 2 &&
			in[1].op == txscript.OP_DUP:

			d.ops = d.ops[2:]
			d.push(decodeStep{context: decodeWrap, name: f_wrap_d})

		case in[0].op == txscript.OP_IF && len(in) >= 3 &&
			in[1].op == txscript.OP_0NOTEQUAL &&
			in[2].op == txscript.OP_SIZE:

			d.ops = d.ops[3:]
			d.push(decodeStep{context: decodeWrap, name: f_wrap_j})

		case in[0].op == txscript.OP_NOTIF:
			d.ops = d.ops[1:]
			d.push(decodeStep{context: decodeEndIfNotIf})

		default:
			return d.unexpected("the start of an OP_IF block")
		}

	case decodeEndIfNotIf:
		if len(d.ops) == 0 {
			return errEnd
		}
		fragment := f_or_c
		if d.next(txscript.OP_IFDUP) {
			d.ops = d.ops[1:]
			fragment = f_or_d
		}
		d.push(
			decodeStep{context: decodeBuild, name: fragment},
			decodeStep{context: decodeSingle},
		)

	case decodeEndIfElse:
		switch {
		case len(d.ops) == 0:
			return errEnd

		case d.next(txscript.OP_IF):
			d.ops = d.ops[1:]
			return d.build(f_or_i)

		case d.next(txscript.OP_NOTIF):
			d.ops = d.ops[1:]
			d.push(
				decodeStep{context: decodeBuild, name: f_andor},
				decodeStep{context: decodeSingle},
			)

		default:
			return d.unexpected("the OP_IF of an or_i or the " +
				"OP_NOTIF of an andor")
		}
	}

	return nil
}

// single reads an expression of type B, K or V that is not an and_v, which is
// the bulk of the decoding. A fragment without sub expressions is read whole,
// and any other one is recognized by the opcodes it ends with.
func (d *decoder) single() error {
	in := d.ops
	if len(in) == 0 {
		return errEnd
	}

	// The numbers some fragments end with, read from the end of the
	// script.
	num1, isNum1 := int64(0), false
	if len(in) >= 2 {
		num1, isNum1 = parseScriptNumber(in[1])
	}

	switch {
	case in[0].op == txscript.OP_1:
		d.ops = d.ops[1:]
		d.add(f_1)

	case in[0].op == txscript.OP_0:
		d.ops = d.ops[1:]
		d.add(f_0)

	case len(in[0].data) == compressedPubKeyLen ||
		len(in[0].data) == xOnlyPubKeyLen:

		key, err := d.key(in[0])
		if err != nil {
			return err
		}
		d.ops = d.ops[1:]
		d.add(f_pk_k, key)

	case len(in) >= 5 && in[0].op == txscript.OP_VERIFY &&
		in[1].op == txscript.OP_EQUAL && len(in[2].data) == 20 &&
		in[3].op == txscript.OP_HASH160 && in[4].op == txscript.OP_DUP:

		key, err := d.keyByHash(in[2].data, in[4].pos)
		if err != nil {
			return err
		}
		d.ops = d.ops[5:]
		d.add(f_pk_h, key)

	case in[0].op == txscript.OP_CHECKSEQUENCEVERIFY && isNum1:
		d.ops = d.ops[2:]
		d.add(f_older, d.number(num1))

	case in[0].op == txscript.OP_CHECKLOCKTIMEVERIFY && isNum1:
		d.ops = d.ops[2:]
		d.add(f_after, d.number(num1))

	case len(in) >= 7 && in[0].op == txscript.OP_EQUAL &&
		in[3].op == txscript.OP_VERIFY &&
		in[4].op == txscript.OP_EQUAL &&
		isHashSize(in[5]) && in[6].op == txscript.OP_SIZE &&
		hashFragment(in[2].op, len(in[1].data)) != "":

		d.ops = d.ops[7:]
		d.add(hashFragment(in[2].op, len(in[1].data)), &AST{
			ctx:        d.ctx,
			identifier: hex.EncodeToString(in[1].data),
			value:      bytes.Clone(in[1].data),
		})

	case len(in) >= 3 && in[0].op == txscript.OP_CHECKMULTISIG:
		return d.multi()

	case len(in) >= 4 && in[0].op == txscript.OP_NUMEQUAL:
		return d.multiA()

	// The wrappers below take a single expression rather than one that may
	// be an and_v, since and_v commutes with them. For instance,
	// c:and_v(X,Y) has the same script as and_v(X,c:Y).
	case in[0].op == txscript.OP_CHECKSIG:
		d.ops = d.ops[1:]
		d.push(
			decodeStep{context: decodeWrap, name: f_wrap_c},
			decodeStep{context: decodeSingle},
		)

	case in[0].op == txscript.OP_VERIFY:
		d.ops = d.ops[1:]
		d.push(
			decodeStep{context: decodeWrap, name: f_wrap_v},
			decodeStep{context: decodeSingle},
		)

	case in[0].op == txscript.OP_0NOTEQUAL:
		d.ops = d.ops[1:]
		d.push(
			decodeStep{context: decodeWrap, name: f_wrap_n},
			decodeStep{context: decodeSingle},
		)

	case len(in) >= 3 && in[0].op == txscript.OP_EQUAL && isNum1:
		d.ops = d.ops[2:]
		d.push(decodeStep{context: decodeThreshW, k: num1})

	case in[0].op == txscript.OP_ENDIF:
		d.ops = d.ops[1:]
		d.push(
			decodeStep{context: decodeEndIf},
			decodeStep{context: decodeExpr},
		)

	// Their first argument is a single expression for a similar reason.
	// or_b(and_v(X,Y),Z), which is not valid, has the same script as
	// and_v(X,or_b(Y,Z)), which may be, so the and_v is left outside.
	case in[0].op == txscript.OP_BOOLAND:
		d.ops = d.ops[1:]
		d.push(
			decodeStep{context: decodeBuild, name: f_and_b},
			decodeStep{context: decodeSingle},
			decodeStep{context: decodeW},
		)

	case in[0].op == txscript.OP_BOOLOR:
		d.ops = d.ops[1:]
		d.push(
			decodeStep{context: decodeBuild, name: f_or_b},
			decodeStep{context: decodeSingle},
			decodeStep{context: decodeW},
		)

	default:
		return d.unexpected("the end of an expression")
	}

	return nil
}

// isHashSize returns whether op pushes 32, the preimage size the hash
// fragments check.
func isHashSize(op scriptOp) bool {
	n, ok := parseScriptNumber(op)
	return ok && n == 32
}

// hashFragment returns the hash fragment whose script hashes with the opcode
// op and compares to a hash of the given size, or "" if there is none.
func hashFragment(op byte, size int) string {
	switch {
	case op == txscript.OP_SHA256 && size == 32:
		return f_sha256

	case op == txscript.OP_RIPEMD160 && size == 20:
		return f_ripemd160

	case op == txscript.OP_HASH256 && size == 32:
		return f_hash256

	case op == txscript.OP_HASH160 && size == 20:
		return f_hash160
	}

	return ""
}

// multi reads a multi, `<k> <key_1> ... <key_n> <n> OP_CHECKMULTISIG`.
func (d *decoder) multi() error {
	in := d.ops
	n, ok := parseScriptNumber(in[1])
	if !ok || n < 1 || n > int64(len(in)-3) {
		return fmt.Errorf("the OP_CHECKMULTISIG at byte %d is not "+
			"preceded by a key count and as many keys", in[0].pos)
	}

	args := make([]*AST, n+1)
	for i := range n {
		key, err := d.key(in[2+i])
		if err != nil {
			return err
		}

		// The keys are read last one first.
		args[n-i] = key
	}

	k, ok := parseScriptNumber(in[2+n])
	if !ok {
		return fmt.Errorf("the keys of the OP_CHECKMULTISIG at byte "+
			"%d are not preceded by a threshold", in[0].pos)
	}
	args[0] = d.number(k)

	d.ops = d.ops[3+n:]
	d.add(f_multi, args...)

	return nil
}

// multiA reads a multi_a, `<key_1> OP_CHECKSIG <key_2> OP_CHECKSIGADD ...
// <key_n> OP_CHECKSIGADD <k> OP_NUMEQUAL`.
func (d *decoder) multiA() error {
	in := d.ops
	k, ok := parseScriptNumber(in[1])
	if !ok {
		return fmt.Errorf("the OP_NUMEQUAL at byte %d is not preceded "+
			"by a threshold", in[0].pos)
	}

	// The keys are read last one first, up to the OP_CHECKSIG of the
	// first.
	var keys []*AST
	pos := 2
	for ; ; pos += 2 {
		if len(in) < pos+2 || (in[pos].op != txscript.OP_CHECKSIGADD &&
			in[pos].op != txscript.OP_CHECKSIG) {

			return fmt.Errorf("the OP_NUMEQUAL at byte %d is not "+
				"preceded by keys, each with an "+
				"OP_CHECKSIGADD, and an OP_CHECKSIG for the "+
				"first", in[0].pos)
		}

		key, err := d.key(in[pos+1])
		if err != nil {
			return err
		}
		keys = append(keys, key)

		if in[pos].op == txscript.OP_CHECKSIG {
			break
		}
	}
	slices.Reverse(keys)

	d.ops = d.ops[pos+2:]
	d.add(f_multi_a, append([]*AST{d.number(k)}, keys...)...)

	return nil
}

// key returns the argument for the public key op pushes.
func (d *decoder) key(op scriptOp) (*AST, error) {
	if len(op.data) != d.ctx.keyLen() {
		return nil, fmt.Errorf("the key at byte %d is %d bytes long, "+
			"but keys are %d bytes long in the %v context", op.pos,
			len(op.data), d.ctx.keyLen(), d.ctx)
	}

	return d.namedKey(op.data)
}

// keyByHash returns the argument for the public key whose HASH160 is hash, as
// KeySource.LookupPubKey finds it, for the pk_h at byte pos.
func (d *decoder) keyByHash(hash []byte, pos int) (*AST, error) {
	if d.keys.LookupPubKey == nil {
		return nil, fmt.Errorf("the pk_h at byte %d needs "+
			"KeySource.LookupPubKey to find its key", pos)
	}

	key, ok := d.keys.LookupPubKey(bytes.Clone(hash))
	if !ok {
		return nil, fmt.Errorf("the key of the pk_h at byte %d, whose "+
			"HASH160 is %x, is unknown", pos, hash)
	}
	if len(key) != d.ctx.keyLen() {
		return nil, fmt.Errorf("the key found for the pk_h at byte %d "+
			"is %d bytes long, but keys are %d bytes long in "+
			"the %v context", pos, len(key), d.ctx.keyLen(), d.ctx)
	}
	if !bytes.Equal(address.Hash160(key), hash) {
		return nil, fmt.Errorf("the key found for the pk_h at byte %d "+
			"does not have the HASH160 %x", pos, hash)
	}

	return d.namedKey(key)
}

// namedKey returns the argument for a public key, named by KeySource.Name the
// first time the key is read.
func (d *decoder) namedKey(key []byte) (*AST, error) {
	name, ok := d.names[string(key)]
	if !ok {
		var err error
		name, err = d.name(key)
		if err != nil {
			return nil, err
		}
		if other, ok := d.named[name]; ok {
			return nil, fmt.Errorf("keys %x and %x are both "+
				"named %q", other, key, name)
		}
		d.names[string(key)] = name
		d.named[name] = bytes.Clone(key)
	}

	return &AST{ctx: d.ctx, identifier: name, value: bytes.Clone(key)}, nil
}

// name returns the identifier KeySource.Name gives a key, or its hex encoding
// when there is no Name.
func (d *decoder) name(key []byte) (string, error) {
	if d.keys.Name == nil {
		return hex.EncodeToString(key), nil
	}

	name, err := d.keys.Name(bytes.Clone(key))
	if err != nil {
		return "", fmt.Errorf("key %x: %w", key, err)
	}

	// createAST splits an expression at these characters, which is why no
	// identifier Parse returns contains one.
	if name == "" || strings.ContainsAny(name, "(),:") {
		return "", fmt.Errorf("key %x is named %q, which Parse cannot "+
			"read back", key, name)
	}

	return name, nil
}

// number returns the argument for a number, as createAST leaves it for
// argCheck to parse and check.
func (d *decoder) number(n int64) *AST {
	return &AST{ctx: d.ctx, identifier: strconv.FormatInt(n, 10)}
}

// add adds an expression read to the stack of expressions.
func (d *decoder) add(fragment string, args ...*AST) {
	d.nodes = append(d.nodes, &AST{
		ctx:        d.ctx,
		identifier: fragment,
		args:       args,
	})
}

// pop removes the last n expressions read and returns them, the last one
// first, which is their order in the script.
func (d *decoder) pop(n int) ([]*AST, error) {
	if len(d.nodes) < n {
		return nil, fmt.Errorf("expected %d expressions, but only %d "+
			"were decoded", n, len(d.nodes))
	}

	popped := slices.Clone(d.nodes[len(d.nodes)-n:])
	slices.Reverse(popped)
	d.nodes = d.nodes[:len(d.nodes)-n]

	return popped, nil
}

// wrap adds a wrapper letter to the last expression read. The wrapper read last
// is the outermost one, so it goes first.
func (d *decoder) wrap(letter string) error {
	if len(d.nodes) == 0 {
		return fmt.Errorf("no expression for the %s: wrapper", letter)
	}

	// A c: on a bare pk_k or pk_h makes it the pk or pkh createAST reads
	// from String's output, so that the nesting depth counts it as it
	// does for Parse.
	node := d.nodes[len(d.nodes)-1]
	if letter == f_wrap_c && node.wrappers == "" {
		switch node.identifier {
		case f_pk_k:
			node.identifier = f_pk
			return nil

		case f_pk_h:
			node.identifier = f_pkh
			return nil
		}
	}

	// With maxNestingDepth letters, a node nests deeper than
	// checkNestingDepth allows wherever it is, counting its own level, so
	// the decoding stops before the letter that would get it there.
	if len(node.wrappers)+1 >= maxNestingDepth {
		return fmt.Errorf("expression nests at least %d levels deep, "+
			"which is more than the maximum nesting depth of %d",
			len(node.wrappers)+2, maxNestingDepth)
	}
	node.wrappers = letter + node.wrappers

	return nil
}

// build builds a fragment from the last expressions read.
func (d *decoder) build(fragment string) error {
	if fragment != f_andor {
		args, err := d.pop(2)
		if err != nil {
			return err
		}
		d.add(fragment, args...)

		return nil
	}

	// The script of andor(X,Y,Z) is [X] NOTIF [Z] ELSE [Y] ENDIF.
	args, err := d.pop(3)
	if err != nil {
		return err
	}
	d.add(fragment, args[0], args[2], args[1])

	return nil
}

// unexpected returns the error for an operation where the decoder expected
// something else.
func (d *decoder) unexpected(expected string) error {
	if len(d.ops) == 0 {
		return errEnd
	}

	return fmt.Errorf("the operation at byte %d is not %s", d.ops[0].pos,
		expected)
}
