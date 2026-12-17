package miniscript

import (
	"strconv"
	"strings"
)

// String returns the expression in the notation Parse reads, written the way
// Bitcoin Core's ToString writes it (miniscript.h in Core e5c0f0b3eea). The
// letters of nested wrappers are merged before a single colon, c:pk_k(K) and
// c:pk_h(K) are written pk(K) and pkh(K), and_v(X,1) is written t:X, or_i(0,X)
// and or_i(X,0) are written l:X and u:X, and andor(X,Y,0) is written
// and_n(X,Y). Numbers are written in decimal, and keys and hashes by their
// identifiers.
//
// A multi_a parsed from a sortedmulti_a is written as sortedmulti_a, so that
// parsing the result in the same context gives an expression with the same
// script.
func (a *AST) String() string {
	var b strings.Builder
	a.writeString(&b, false)
	return b.String()
}

// writeString writes the expression to b. wrapped tells whether the node is
// the argument of a wrapper whose letter has already been written, in which
// case a node that is not a wrapper itself needs a colon before it.
func (a *AST) writeString(b *strings.Builder, wrapped bool) {
	if letter, arg := a.wrapperLetter(); arg != nil {
		b.WriteString(letter)
		arg.writeString(b, true)
		return
	}

	if wrapped {
		b.WriteByte(':')
	}

	// The node whose arguments are written, which for pk(K) and pkh(K) is
	// the pk_k or pk_h under the c: wrapper.
	owner, name := a, a.identifier
	args := a.args
	switch {
	case a.identifier == f_wrap_c:
		owner, name = a.args[0], f_pk
		if owner.identifier == f_pk_h {
			name = f_pkh
		}
		args = owner.args

	case a.identifier == f_andor && a.args[2].identifier == f_0:
		name, args = f_and_n, a.args[:2]

	case a.identifier == f_multi_a && a.sortedKeys:
		name = f_sortedmulti_a
	}

	b.WriteString(name)
	if len(args) == 0 {
		return
	}

	b.WriteByte('(')
	for i, arg := range args {
		if i > 0 {
			b.WriteByte(',')
		}

		switch {
		case owner.isSubExpression(i):
			arg.writeString(b, false)

		case i == 0 && owner.hasNumberArg():
			b.WriteString(strconv.FormatUint(arg.num, 10))

		default:
			b.WriteString(arg.identifier)
		}
	}
	b.WriteByte(')')
}

// wrapperLetter returns the letter a node is written with when it is written
// as a wrapper, along with the argument it wraps, or a nil argument when the
// node is written as a fragment. As in Core, t:, l: and u: are written as
// wrappers, and c: is not when it wraps pk_k or pk_h, since the two are
// written pk(K) and pkh(K).
func (a *AST) wrapperLetter() (string, *AST) {
	switch a.identifier {
	case f_wrap_c:
		if a.args[0].identifier == f_pk_k ||
			a.args[0].identifier == f_pk_h {

			return "", nil
		}
		return f_wrap_c, a.args[0]

	case f_wrap_a, f_wrap_s, f_wrap_d, f_wrap_v, f_wrap_j, f_wrap_n:
		return a.identifier, a.args[0]

	case f_and_v:
		if a.args[1].identifier == f_1 {
			return f_wrap_t, a.args[0]
		}

	case f_or_i:
		if a.args[0].identifier == f_0 {
			return f_wrap_l, a.args[1]
		}
		if a.args[1].identifier == f_0 {
			return f_wrap_u, a.args[0]
		}
	}

	return "", nil
}

// hasNumberArg returns whether the first argument of the node is a number,
// which it is for the time lock of older and after and for the threshold of
// thresh, multi and multi_a.
func (a *AST) hasNumberArg() bool {
	switch a.identifier {
	case f_older, f_after, f_thresh, f_multi, f_multi_a:
		return true
	}

	return false
}
