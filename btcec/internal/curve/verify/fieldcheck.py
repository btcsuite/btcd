#!/usr/bin/env python3
"""Machine check of the 4x64 field multiplication feMul in field.go.

The script reads the statements between "BEGIN CHECKED feMul" and
"END CHECKED" and interprets them twice at once:

  * over intervals, to prove that every product fits in 128 bits, every
    carry assigned to _ is zero, and to bound every value;

  * over polynomials with integer coefficients in the input limbs, to prove
    that the four output limbs encode a*b mod p for every input.

Each bits.Mul64(x, y) = (h, l) is modelled exactly by a fresh variable h
and l = x*y - 2^64*h, and each bits.Add64(x, y, c) = (s, c') by a fresh
carry c' and s = x + y + c - 2^64*c'. All statements are then polynomial
identities, and the program computes a*b mod p iff out - a*b is the zero
polynomial once its coefficients are reduced mod p. That is a proof for all
inputs, not a test; the only assumptions are the Go semantics of the few
statement forms below, and the interpreter rejects anything else.

One carry, on the line marked FOLD, cannot be shown to be zero with
intervals alone: it is zero because when the previous fold carries, the
value has wrapped to below 2^67. That step is proved with Z3 on bit-vectors
(prove_fold), for every t0..t3 and every w up to the bound that the
interval analysis found for it. The polynomial identity is checked with the
FOLD carry kept as a variable of weight 2^256, so the two parts together
cover the whole function.

The short helpers fold (used by add and mulInt), sub and half are proved with Z3
alone, from their source lines between the same markers (prove_short).

Usage: fieldcheck.py path/to/field.go     (needs the z3-solver package)
"""

import re
import sys

P = 2**256 - 2**32 - 977
K = 2**32 + 977
CONST = {"feK": K, "0": 0}
W64 = 2**64


class Poly:
    """Polynomial with int coefficients; keys are sorted tuples of names."""

    def __init__(self, terms=None):
        self.t = {k: v for k, v in (terms or {}).items() if v != 0}

    @staticmethod
    def const(c):
        return Poly({(): c})

    @staticmethod
    def var(name):
        return Poly({(name,): 1})

    def __add__(self, o):
        r = dict(self.t)
        for k, v in o.t.items():
            r[k] = r.get(k, 0) + v
        return Poly(r)

    def __sub__(self, o):
        return self + o.scale(-1)

    def scale(self, c):
        return Poly({k: v * c for k, v in self.t.items()})

    def __mul__(self, o):
        r = {}
        for k1, v1 in self.t.items():
            for k2, v2 in o.t.items():
                k = tuple(sorted(k1 + k2))
                r[k] = r.get(k, 0) + v1 * v2
        return Poly(r)

    def mod(self, m):
        return Poly({k: v % m for k, v in self.t.items()})

    def is_zero(self):
        return not self.t


class Overflow(Exception):
    pass


class Val:
    """A 64-bit machine value: its exact polynomial and an interval."""

    def __init__(self, poly, lo, hi):
        assert 0 <= lo <= hi
        if hi >= W64:
            raise Overflow("value may reach %d bits" % hi.bit_length())
        self.poly, self.lo, self.hi = poly, lo, hi


class Interp:
    def __init__(self):
        self.env = {}
        self.fresh = 0
        self.out = {}
        self.fold_carry = None
        self.wbound = None
        self.value_bounds = 0

    def number_fits(self, dst, s):
        """Value-level proof that a dropped carry into limb t_k is zero.

        The accumulator limbs t_0..t_k (with s, the full sum, in place of
        t_k) form one exact number N = sum t_j*2^(64j). During the product
        rows N is a partial product, a polynomial in the input limbs alone
        with nonnegative coefficients (all splits cancel), so its maximum
        over the inputs is its value at all limbs = 2^64-1. If that maximum
        is below 2^(64(k+1)), the sum s is below 2^64 and the carry is 0.
        """
        m = re.fullmatch(r"t(\d)", dst)
        if not m:
            return False
        k = int(m.group(1))
        n = s.scale(W64**k)
        for j in range(k):
            n = n + self.env["t%d" % j].poly.scale(W64**j)
        top = 0
        for mono, coef in n.t.items():
            if coef < 0 or any(v[0] not in "ab" for v in mono):
                return False
            top += coef * (W64 - 1)**len(mono)
        return top < W64**(k + 1)

    def new_var(self, prefix):
        self.fresh += 1
        return "%s%d" % (prefix, self.fresh)

    def operand(self, e):
        e = e.strip()
        m = re.fullmatch(r"(\w+)\s*\*\s*(\w+)", e)
        if m:
            x, k = self.operand(m.group(1)), self.operand(m.group(2))
            if not (k.lo == k.hi and set(k.poly.t) <= {()}):
                raise SyntaxError("only products with constants: %r" % e)
            c = k.lo
            return Val(x.poly.scale(c), x.lo * c, x.hi * c)
        if e in CONST:
            return Val(Poly.const(CONST[e]), CONST[e], CONST[e])
        if re.fullmatch(r"\w+", e):
            return self.env[e]
        raise SyntaxError("unsupported operand: %r" % e)

    def split(self, poly, lo, hi, prefix):
        """Split an exact value into (low 64 bits, high part)."""
        if hi < W64:
            return Val(poly, lo, hi), Val(Poly(), 0, 0)
        h = self.new_var(prefix)
        hp = Poly.var(h)
        return (Val(poly - hp.scale(W64), 0, W64 - 1),
                Val(hp, lo >> 64, hi >> 64))

    def stmt(self, line):
        fold = line.endswith("// FOLD")
        line = re.sub(r"\s*//.*$", "", line)
        m = re.fullmatch(r"(\w+), (\w+) = bits\.Mul64\((.+), (.+)\)", line)
        if m:
            x, y = self.operand(m.group(3)), self.operand(m.group(4))
            lo, hi = self.split(x.poly * y.poly, x.lo * y.lo, x.hi * y.hi,
                                "h")
            self.env[m.group(1)], self.env[m.group(2)] = hi, lo
            return
        m = re.fullmatch(r"(\w+), (\w+) = bits\.Add64\((.+), (.+), (.+)\)",
                         line)
        if m:
            x, y, c = (self.operand(m.group(i)) for i in (3, 4, 5))
            if c.hi > 1:
                raise Overflow("carry input above 1")
            s = x.poly + y.poly + c.poly
            shi = x.hi + y.hi + c.hi
            if m.group(2) == "_" and shi >= W64 and not fold and \
                    self.number_fits(m.group(1), s):
                # The carry is zero by the value-level bound below.
                self.env[m.group(1)] = Val(s, x.lo + y.lo + c.lo, W64 - 1)
                self.value_bounds += 1
                return
            lo, carry = self.split(s, x.lo + y.lo + c.lo, shi, "c")
            self.env[m.group(1)] = lo
            if m.group(2) == "_":
                if carry.hi != 0:
                    if not fold:
                        raise Overflow("dropped carry may be 1: %s" % line)
                    self.fold_carry = carry
            else:
                self.env[m.group(2)] = carry
            return
        m = re.fullmatch(r"(r\.n\[\d\]|\w+) = (\w+)", line)
        if m:
            v = self.operand(m.group(2))
            if m.group(1).startswith("r.n["):
                self.out[int(m.group(1)[4])] = v
            else:
                self.env[m.group(1)] = v
            return
        raise SyntaxError("unsupported statement: %r" % line)


def check_mul(lines):
    it = Interp()
    for p in "ab":
        for i in range(4):
            n = "%s%d" % (p, i)
            it.env[n] = Val(Poly.var(n), 0, W64 - 1)
    names = ["t%d" % i for i in range(8)] + \
        ["h0", "h1", "h2", "h3", "l0", "l1", "l2", "l3", "c", "w"]
    for n in names:
        it.env.setdefault(n, Val(Poly(), 0, 0))
    fold_line = None
    for i, line in enumerate(lines):
        if line.startswith("h0, l0 = bits.Mul64(w, feK)"):
            it.wbound = it.env["w"].hi
            fold_line = i
        it.stmt(line)
    if sorted(it.out) != [0, 1, 2, 3]:
        raise AssertionError("not all output limbs written")
    if it.fold_carry is None or fold_line is None:
        raise AssertionError("expected one FOLD carry after the w*K step")
    out = sum((it.out[i].poly.scale(W64**i) for i in range(4)), Poly())
    out = out + it.fold_carry.poly.scale(2**256)
    a = sum((Poly.var("a%d" % i).scale(W64**i) for i in range(4)), Poly())
    b = sum((Poly.var("b%d" % i).scale(W64**i) for i in range(4)), Poly())
    if not (out - a * b).mod(P).is_zero():
        raise AssertionError("output is not a*b mod p")
    print("feMul: %d statements, %d exact splits, %d carries dropped by "
          "value bounds; output + fold*2^256 = a*b mod p for all inputs; "
          "no other dropped carry can be 1; w < 2^%d" %
          (len(lines), it.fresh, it.value_bounds, it.wbound.bit_length()))
    return lines[fold_line:], it.wbound


def prove_fold(tail, wbound):
    """Prove with Z3 that the FOLD carry of the tail statements is zero."""
    import z3
    env = {}
    for i in range(4):
        env["t%d" % i] = z3.BitVec("t%d" % i, 64)
    w = z3.BitVec("w", 64)
    env["w"] = w
    s = z3.Solver()
    s.add(z3.ULE(w, wbound))
    fold = None

    def opnd(e):
        e = e.strip()
        m = re.fullmatch(r"(\w+)\s*\*\s*(\w+)", e)
        if m:
            return opnd(m.group(1)) * opnd(m.group(2))
        if e in CONST:
            return z3.BitVecVal(CONST[e], 64)
        return env[e]

    for line in tail:
        is_fold = line.endswith("// FOLD")
        line = re.sub(r"\s*//.*$", "", line)
        m = re.fullmatch(r"(\w+), (\w+) = bits\.Mul64\((.+), (.+)\)", line)
        if m:
            p = z3.ZeroExt(64, opnd(m.group(3))) * \
                z3.ZeroExt(64, opnd(m.group(4)))
            env[m.group(1)] = z3.Extract(127, 64, p)
            env[m.group(2)] = z3.Extract(63, 0, p)
            continue
        m = re.fullmatch(r"(\w+), (\w+) = bits\.Add64\((.+), (.+), (.+)\)",
                         line)
        if m:
            x, y, c = (z3.ZeroExt(1, opnd(m.group(i))) for i in (3, 4, 5))
            sm = x + y + c
            env[m.group(1)] = z3.Extract(63, 0, sm)
            carry = z3.ZeroExt(63, z3.Extract(64, 64, sm))
            if m.group(2) == "_":
                if is_fold:
                    fold = carry
            else:
                env[m.group(2)] = carry
            continue
        m = re.fullmatch(r"(r\.n\[\d\]|\w+) = (\w+)", line)
        if m:
            if not m.group(1).startswith("r.n["):
                env[m.group(1)] = opnd(m.group(2))
            continue
        raise SyntaxError(line)
    if fold is None:
        raise AssertionError("no FOLD line in the tail")
    s.add(fold != 0)
    if s.check() != z3.unsat:
        raise AssertionError("FOLD carry can be 1: %s" % s.model())
    print("feMul: the FOLD carry is 0 for all t0..t3 and all w within the "
          "bound (Z3)")


class Bits:
    """Runs the statements of a short block on Z3 bit-vectors. An "if c != 0"
    is run on both ways, and the values are joined after it."""

    def __init__(self, env):
        self.env = env

    def operand(self, e):
        import z3
        e = e.strip()
        if e.startswith("-(") and e.endswith(")"):
            return -self.operand(e[2:-1])
        if re.fullmatch(r"-\w+", e):
            return -self.operand(e[1:])
        m = re.fullmatch(r"(.+?)\s*(\||>>|<<|&|\*)\s*(.+)", e)
        if m and "|" in e:
            m = re.fullmatch(r"(.+?)\s*(\|)\s*(.+)", e)
        if m:
            x, y = self.operand(m.group(1)), self.operand(m.group(3))
            return {"|": lambda: x | y, "&": lambda: x & y,
                    "*": lambda: x * y, "<<": lambda: x << y,
                    ">>": lambda: z3.LShR(x, y)}[m.group(2)]()
        if re.fullmatch(r"\d+", e):
            return z3.BitVecVal(int(e), 64)
        if e == "feP0":
            return z3.BitVecVal(P % W64, 64)
        if e in CONST:
            return z3.BitVecVal(CONST[e], 64)
        return self.env[e]

    def run(self, lines):
        import z3
        lines = list(lines)
        while lines:
            line = lines.pop(0)
            if line == "if c != 0 {":
                end = lines.index("}")
                taken = Bits(dict(self.env))
                taken.run(lines[:end])
                del lines[:end + 1]
                cond = self.env["c"] != 0
                for k, v in taken.env.items():
                    self.env[k] = z3.If(cond, v, self.env[k])
                continue
            m = re.fullmatch(
                r"(\S+), (\w+) = bits\.(Add|Sub)64\((.+), (.+), (.+)\)", line)
            if m:
                x, y, c = (z3.ZeroExt(1, self.operand(m.group(i)))
                           for i in (4, 5, 6))
                r = x + y + c if m.group(3) == "Add" else x - y - c
                self.env[m.group(1)] = z3.Extract(63, 0, r)
                self.env[m.group(2)] = z3.ZeroExt(63, z3.Extract(64, 64, r))
                continue
            m = re.fullmatch(r"(\S+) (\+|-)= (.+)", line)
            if m:
                x, y = self.env[m.group(1)], self.operand(m.group(3))
                self.env[m.group(1)] = x + y if m.group(2) == "+" else x - y
                continue
            m = re.fullmatch(r"(\S+) = (.+)", line)
            if m:
                self.env[m.group(1)] = self.operand(m.group(2))
                continue
            raise SyntaxError("unsupported statement: %r" % line)


def prove_short(src):
    """Prove fold, sub and half for all inputs. Each one is an equation between
    exact integers (320 bits hold all of them without wrapping around, and the
    difference of sub is taken mod 2^320 on both sides)."""
    import z3

    def limbs(name):
        return [z3.BitVec("%s%d" % (name, i), 64) for i in range(4)]

    def number(limb):
        return z3.ZeroExt(64, z3.Concat(*reversed(limb)))

    def prove(name, env, assume, claim, text):
        b = Bits(env)
        b.run(block(src, name))
        s = z3.Solver()
        s.add(*assume)
        s.add(z3.Not(claim(b.env)))
        if s.check() != z3.unsat:
            raise AssertionError("%s is wrong: %s" % (name, s.model()))
        print("%s: %s (Z3)" % (name, text))

    p = z3.BitVecVal(P, 320)
    a, b, t = limbs("a"), limbs("b"), limbs("t")
    zero = z3.BitVecVal(0, 64)
    out = lambda env, v: number([env["%s[%d]" % (v, i)] for i in range(4)])

    # The carry c stands for c*2^256, which is c*p + c*K.
    c = z3.BitVec("c", 64)
    c320 = z3.ZeroExt(256, c)
    value = number(t) + (c320 << 256)
    prove("fold", dict({"t[%d]" % i: t[i] for i in range(4)}, c=c),
          [z3.ULE(c, 1)],
          lambda env: z3.Or(out(env, "t") == value - c320 * p,
                            out(env, "t") == value - (c320 + 1) * p),
          "the result is t + c*2^256 minus c*p or (c+1)*p for c = 0 and 1")

    env = {"a.n[%d]" % i: a[i] for i in range(4)}
    env.update({"b.n[%d]" % i: b[i] for i in range(4)})
    env.update({"t%d" % i: zero for i in range(4)}, c=zero)
    prove("sub", env, [],
          lambda env: z3.Or(*(out(env, "r.n") ==
                                number(a) - number(b) + k * p
                              for k in range(3))),
          "the result is a - b, a - b + p or a - b + 2p")

    env = {"a.n[%d]" % i: a[i] for i in range(4)}
    prove("half", dict(env, c=zero, odd=zero), [],
          lambda env: z3.Or(out(env, "r.n") * 2 == number(a),
                            out(env, "r.n") * 2 == number(a) + p),
          "twice the result is a or a + p")


def block(src, name):
    m = re.search(r"// BEGIN CHECKED %s\n(.*?)// END CHECKED" % name, src, re.S)
    if not m:
        raise SystemExit("no CHECKED block for " + name)
    lines = [l.strip() for l in m.group(1).splitlines()]
    return [l for l in lines if l and not l.startswith("//")]


def main(path):
    src = open(path).read()
    tail, wbound = check_mul(block(src, "feMul"))
    prove_fold(tail, wbound)
    prove_short(src)


if __name__ == "__main__":
    main(sys.argv[1] if len(sys.argv) > 1 else "../field.go")
