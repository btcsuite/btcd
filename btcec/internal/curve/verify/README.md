# Machine checks for the field arithmetic

`fieldcheck.py` proves, from the source lines of `feMul` in `../field.go`,
that the 4x64 multiplication never overflows and returns `a*b mod p` for all
inputs, and (with Z3) that the one carry it drops after the final fold is
always zero. It also proves with Z3, from their source lines, that `fold`
(used by `add` and `mulInt`), `sub` and `half` are correct for all inputs.

`mutants.py` is a sanity check of the checker, not a proof of anything: it
applies a fixed list of token swaps (operand indices, carry inputs, the K
constant) to each checked line, and deletes each statement in turn, and
confirms that `fieldcheck.py` rejects every resulting program except two
listed equivalent mutants. It does not try every possible
single-token change.

The amd64 assembly is not proved. It computes the same steps and is
compared with `feMul` limb for limb by `TestFieldAsmMatchesGo` and
`FuzzFieldMulSqr`; squaring is
compared with `feMul(r, a, a)`. The exponents of the inversion and square
root addition chains are checked by `TestAdditionChainExponents`.

    python3 -m venv /tmp/z3 && /tmp/z3/bin/pip install z3-solver
    /tmp/z3/bin/python fieldcheck.py ../field.go   # about 15 s
    /tmp/z3/bin/python mutants.py ../field.go      # a few minutes

Run both after any change to a checked block. `mutants.py` takes the names of
blocks to check only these.
