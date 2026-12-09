// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package txscript

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
)

// This file holds a model of BIP-360 spend validation written from the text
// of the BIP (section "Script Validation") and of BIP 342, independently of
// the script engine, and a fuzz target that compares the engine with it.
// The model computes its tagged hashes with crypto/sha256 rather than
// chainhash, and decodes scripts on its own.

// p2mrModelVerdict is the outcome the model predicts for a P2MR spend.
type p2mrModelVerdict int

const (
	// p2mrModelFail: the spend is invalid.
	p2mrModelFail p2mrModelVerdict = iota

	// p2mrModelSucceed: the spend is valid.
	p2mrModelSucceed

	// p2mrModelUnknown: the spend executes a tapscript the model does
	// not evaluate, so either outcome is possible.
	p2mrModelUnknown
)

// modelTaggedHash is BIP 340's hash_tag(x) = SHA256(SHA256(tag) ||
// SHA256(tag) || x).
func modelTaggedHash(tag string, parts ...[]byte) []byte {
	tagHash := sha256.Sum256([]byte(tag))
	h := sha256.New()
	h.Write(tagHash[:])
	h.Write(tagHash[:])
	for _, p := range parts {
		h.Write(p)
	}

	return h.Sum(nil)
}

// modelCompactSize is Bitcoin's CompactSize encoding of n.
func modelCompactSize(n int) []byte {
	switch {
	case n < 0xfd:
		return []byte{byte(n)}
	case n <= 0xffff:
		return binary.LittleEndian.AppendUint16([]byte{0xfd}, uint16(n))
	default:
		return binary.LittleEndian.AppendUint32([]byte{0xfe}, uint32(n))
	}
}

// modelMerkleRoot computes r from the script s and control block c, as in
// the BIP-360 validation steps (k_0 is the tapleaf hash, then one TapBranch
// per 32-byte path element, sorted).
func modelMerkleRoot(s, c []byte) []byte {
	k := modelTaggedHash("TapLeaf", []byte{c[0] & 0xfe},
		modelCompactSize(len(s)), s)
	for j := 0; 1+32*j < len(c); j++ {
		e := c[1+32*j : 33+32*j]
		if bytes.Compare(k, e) < 0 {
			k = modelTaggedHash("TapBranch", k, e)
		} else {
			k = modelTaggedHash("TapBranch", e, k)
		}
	}

	return k
}

// modelIsOpSuccess reports whether op is an OP_SUCCESSx opcode, from the
// list in BIP 342.
func modelIsOpSuccess(op byte) bool {
	switch {
	case op == 80, op == 98, op >= 126 && op <= 129,
		op >= 131 && op <= 134, op >= 137 && op <= 138,
		op >= 141 && op <= 142, op >= 149 && op <= 153,
		op >= 187 && op <= 254:
		return true
	}

	return false
}

// modelScanTapscript decodes a tapscript as BIP 342 requires before
// execution. It returns whether an OP_SUCCESSx is encountered, and whether
// the script decodes up to that point (or to its end).
func modelScanTapscript(script []byte) (opSuccess, decodes bool) {
	for i := 0; i < len(script); {
		op := script[i]
		i++

		if modelIsOpSuccess(op) {
			return true, true
		}

		var n int
		switch {
		case op >= 0x01 && op <= 0x4b:
			n = int(op)
		case op == 0x4c:
			if i+1 > len(script) {
				return false, false
			}
			n = int(script[i])
			i++
		case op == 0x4d:
			if i+2 > len(script) {
				return false, false
			}
			n = int(binary.LittleEndian.Uint16(script[i:]))
			i += 2
		case op == 0x4e:
			if i+4 > len(script) {
				return false, false
			}
			n = int(binary.LittleEndian.Uint32(script[i:]))
			i += 4
		}
		if n > len(script)-i {
			return false, false
		}
		i += n
	}

	return false, true
}

// Leaf scripts whose result the model knows, given the initial stack.
var (
	modelScriptTrue     = []byte{0x51}                         // OP_TRUE
	modelScriptDropTrue = []byte{0x75, 0x51}                   // OP_DROP OP_TRUE
	modelScriptReturn   = []byte{0x6a}                         // OP_RETURN
	modelScriptIf       = []byte{0x63, 0x51, 0x67, 0x51, 0x68} // OP_IF OP_TRUE OP_ELSE OP_TRUE OP_ENDIF
	modelScriptMultisig = []byte{0x51, 0x51, 0x51, 0xae}       // 1 <1> 1 OP_CHECKMULTISIG
)

// modelExecute returns the result of executing a known tapscript with the
// given initial stack, after the BIP 342 pre-execution checks.
func modelExecute(script []byte, stack [][]byte) p2mrModelVerdict {
	verdict := func(ok bool) p2mrModelVerdict {
		if ok {
			return p2mrModelSucceed
		}
		return p2mrModelFail
	}

	switch {
	// The final stack must be exactly one true element.
	case bytes.Equal(script, modelScriptTrue):
		return verdict(len(stack) == 0)

	case bytes.Equal(script, modelScriptDropTrue):
		return verdict(len(stack) == 1)

	case bytes.Equal(script, modelScriptReturn):
		return p2mrModelFail

	// Tapscript's MINIMALIF: the OP_IF argument must be empty or 0x01.
	case bytes.Equal(script, modelScriptIf):
		return verdict(len(stack) == 1 && (len(stack[0]) == 0 ||
			bytes.Equal(stack[0], []byte{0x01})))

	// OP_CHECKMULTISIG is disabled in tapscript.
	case bytes.Equal(script, modelScriptMultisig):
		return p2mrModelFail
	}

	return p2mrModelUnknown
}

// p2mrModel predicts the consensus outcome of spending the P2MR output with
// witness program q through the given witness, with the P2MR and tapscript
// rules active.
func p2mrModel(q []byte, witness [][]byte) p2mrModelVerdict {
	// BIP 141 (as in Bitcoin Core): a witness program that is false as a
	// number, such as all zeros, fails before any version rules.
	isFalse := true
	for i, b := range q {
		if b != 0 && (i != len(q)-1 || b != 0x80) {
			isFalse = false
		}
	}
	if isFalse {
		return p2mrModelFail
	}

	// Fail if the witness stack does not have two or more elements.
	if len(witness) < 2 {
		return p2mrModelFail
	}

	// Fail with exactly two elements and the last starting with 0x50.
	last := witness[len(witness)-1]
	if len(witness) == 2 && len(last) > 0 && last[0] == 0x50 {
		return p2mrModelFail
	}

	// Remove the annex.
	if len(witness) >= 3 && len(last) > 0 && last[0] == 0x50 {
		witness = witness[:len(witness)-1]
	}

	s, c := witness[len(witness)-2], witness[len(witness)-1]
	stack := witness[:len(witness)-2]

	// The control block is 1 + 32*m bytes, 0 <= m <= 128, and the low
	// bit of c[0] must be 1.
	if len(c) < 1 || (len(c)-1)%32 != 0 || (len(c)-1)/32 > 128 {
		return p2mrModelFail
	}
	if c[0]&1 != 1 {
		return p2mrModelFail
	}

	if !bytes.Equal(modelMerkleRoot(s, c), q) {
		return p2mrModelFail
	}

	// Depth zero succeeds immediately.
	if len(c) == 1 {
		return p2mrModelSucceed
	}

	// Unknown leaf versions succeed.
	if c[0]&0xfe != 0xc0 {
		return p2mrModelSucceed
	}

	// BIP 342: OP_SUCCESSx first, then decoding, then the initial stack
	// limits, then execution.
	opSuccess, decodes := modelScanTapscript(s)
	switch {
	case opSuccess:
		return p2mrModelSucceed
	case !decodes:
		return p2mrModelFail
	}

	if len(stack) > 1000 {
		return p2mrModelFail
	}
	for _, elem := range stack {
		if len(elem) > 520 {
			return p2mrModelFail
		}
	}

	return modelExecute(s, stack)
}

// p2mrFuzzWitness builds a P2MR witness and output program from fuzz
// input. The leaf script comes from a menu of scripts the model knows, or
// is taken as is; the control block from a leaf version byte, a parity bit
// and a Merkle path whose length need not be a multiple of 32. The output
// commits to the root the witness proves, unless wrongRoot is set.
func p2mrFuzzWitness(scriptSel, leafVersion byte, parity bool,
	path, stackData, extra []byte, wrongRoot bool) ([]byte, wire.TxWitness) {

	menu := [][]byte{
		modelScriptTrue, modelScriptDropTrue, modelScriptReturn,
		modelScriptIf, modelScriptMultisig,
		{0x50},             // OP_SUCCESS80
		{0x6a, 0x50},       // OP_RETURN OP_SUCCESS80
		{0x4c, 0x05, 0x50}, // truncated push hiding OP_SUCCESS80
		{0x4d, 0x01},       // truncated push length
		{},                 // empty script
	}
	var script []byte
	if int(scriptSel) < len(menu) {
		script = menu[scriptSel]
	} else {
		// Any other selector takes the leaf script from the start
		// of the extra data.
		script = extra
		extra = nil
	}

	cb := []byte{leafVersion & 0xfe}
	if parity {
		cb[0] |= 1
	}
	cb = append(cb, path...)

	// The initial stack: each element is a length byte and its data. A
	// first byte of 0xfe asks for 1001 empty elements, and 0xfd for one
	// element of 521 bytes.
	var stack [][]byte
	switch {
	case len(stackData) > 0 && stackData[0] == 0xfe:
		stack = make([][]byte, 1001)
		for i := range stack {
			stack[i] = []byte{}
		}
	case len(stackData) > 0 && stackData[0] == 0xfd:
		stack = [][]byte{make([]byte, 521)}
	default:
		for len(stackData) > 0 {
			n := min(int(stackData[0]), len(stackData)-1)
			stack = append(stack, stackData[1:1+n])
			stackData = stackData[1+n:]
		}
	}

	witness := append(wire.TxWitness{}, stack...)
	witness = append(witness, script, cb)

	// Anything left is one more element, which is an annex when it
	// starts with 0x50.
	if len(extra) > 0 {
		witness = append(witness, extra)
	}

	var q []byte
	if len(cb) >= 1 {
		q = modelMerkleRoot(script, cb[:1+(len(cb)-1)/32*32])
	}
	if wrongRoot {
		q[0] ^= 0x01
	}

	return q, witness
}

// FuzzP2MRSpend compares the script engine with the model of BIP-360
// validation on P2MR spends built from fuzz input, and checks that the rules
// behave as a soft fork: a spend valid under the standard flags is valid by
// consensus, and one valid with the P2MR rules is valid without them.
func FuzzP2MRSpend(f *testing.F) {
	sibling := bytes.Repeat([]byte{0x42}, 32)

	// scriptSel, leafVersion, parity, path, stack, extra, wrongRoot.
	f.Add(byte(0), byte(0xc0), true, sibling, []byte{}, []byte{}, false)
	f.Add(byte(0), byte(0xc0), false, sibling, []byte{}, []byte{}, false)
	f.Add(byte(0), byte(0xc0), true, []byte{}, []byte{1, 2}, []byte{},
		false)
	f.Add(byte(1), byte(0xc0), true, sibling, []byte{0}, []byte{0x50},
		false)
	f.Add(byte(1), byte(0xc0), true, sibling, []byte{0xfd}, []byte{},
		false)
	f.Add(byte(3), byte(0xc0), true, sibling, []byte{1, 2}, []byte{},
		false)
	f.Add(byte(4), byte(0xc0), true, sibling, []byte{}, []byte{}, false)
	f.Add(byte(5), byte(0xc0), true, sibling, []byte{0xfe}, []byte{},
		false)
	f.Add(byte(7), byte(0xc0), true, sibling, []byte{}, []byte{}, false)
	f.Add(byte(2), byte(0xfa), true, sibling, []byte{}, []byte{}, false)
	f.Add(byte(2), byte(0xfa), false, sibling, []byte{}, []byte{}, false)
	f.Add(byte(0), byte(0xc0), true, sibling[:31], []byte{}, []byte{},
		false)
	f.Add(byte(0), byte(0xc0), true, bytes.Repeat(sibling, 129),
		[]byte{}, []byte{}, false)
	f.Add(byte(0), byte(0xc0), true, sibling, []byte{}, []byte{}, true)
	f.Add(byte(0xff), byte(0xc0), true, sibling, []byte{},
		[]byte{0x00, 0x51}, false)

	f.Fuzz(func(t *testing.T, scriptSel, leafVersion byte, parity bool,
		path, stackData, extra []byte, wrongRoot bool) {

		q, witness := p2mrFuzzWitness(
			scriptSel, leafVersion, parity, path, stackData, extra,
			wrongRoot,
		)
		pkScript, err := PayToMerkleRootScript(q)
		if err != nil {
			t.Fatal(err)
		}

		consensus := p2mrTestSpend(
			pkScript, witness, p2mrVectorConsensusFlags,
		)
		switch p2mrModel(q, witness) {
		case p2mrModelFail:
			if consensus == nil {
				t.Fatalf("engine accepts a spend the model "+
					"rejects: %x", [][]byte(witness))
			}
		case p2mrModelSucceed:
			if consensus != nil {
				t.Fatalf("engine rejects a spend the model "+
					"accepts: %v: %x", consensus,
					[][]byte(witness))
			}
		}

		standard := p2mrTestSpend(pkScript, witness, StandardVerifyFlags)
		if standard == nil && consensus != nil {
			t.Fatalf("standard but not valid: %v", consensus)
		}

		if consensus == nil {
			err := p2mrTestSpend(pkScript, witness,
				p2mrVectorConsensusFlags&^ScriptVerifyP2MR)
			if err != nil {
				t.Fatalf("valid with the P2MR rules but not "+
					"without: %v", err)
			}
		}
	})
}

// TestP2MRModelVectors checks the model itself against the official
// spending vectors, so that the fuzz target compares the engine with a model
// that agrees with the BIP's own vectors.
func TestP2MRModelVectors(t *testing.T) {
	t.Parallel()

	vectors := loadP2MRSpendingVectors(t)

	n := 0
	for _, group := range vectors.ScriptPathSpending {
		signed := mustDecodeTx(t, group.Auxiliary.FullySignedTx)
		for _, in := range group.InputSpending {
			idx := in.Given.TxinIndex
			pkScript := mustDecodeHex(t,
				group.Given.UtxosSpent[idx].ScriptPubKey)

			got := p2mrModel(pkScript[2:], signed.TxIn[idx].Witness)
			if got == p2mrModelFail {
				t.Fatalf("model rejects valid vector input %d",
					idx)
			}
			n++
		}
	}
	for _, v := range vectors.InvalidSpending {
		tx := mustDecodeTx(t, v.Given.RawTx)
		pkScript := mustDecodeHex(t, v.Given.UtxoSpent.ScriptPubKey)

		// Signature failures are outside the model, which then
		// cannot tell.
		got := p2mrModel(pkScript[2:], tx.TxIn[0].Witness)
		if got == p2mrModelSucceed {
			t.Fatalf("model accepts invalid vector %s", v.ID)
		}
		n++
	}
	if n != 22 {
		t.Fatalf("checked %d vectors, want 22", n)
	}
}
