Text-based test vectors (`*.txt`) taken from:

https://github.com/rust-bitcoin/rust-miniscript/blob/698b97f/src/miniscript/ms_tests.rs

The type of a malleable expression used to list the "s", "f" and "e"
properties, to which BIP379 gives no meaning for one, so they were dropped from
the entries that carried them. That correction has since been made upstream
(rust-bitcoin/rust-miniscript#1037), and every expression in these files now
carries the same type as the file above.

The `props_from_rust*.tsv` and `scripts_from_rust*.tsv` vectors are generated
from the same commit by the extraction harness in the `test-vector-extraction`
branch of that repository, which prints the properties, the encoded scripts and
the descriptor-level results the crate computes.

`limits.txt` and `limits_tap.txt` are BIP379's limit vectors, copied from
`bip-0379/` in https://github.com/bitcoin/bips at `01b72c1d`. Each line holds an
expression at a resource limit or one past it, the limit, and `within` or
`over`.

`decoded_from_rust.tsv` (P2WSH) and `decoded_from_rust_tap.tsv` (Tapscript)
list scripts with what rust-miniscript at `698b97f` decodes them to. A line
holds the script in hex, then the expression, with the keys of the files above
written as their letters, and whether it is sane, or only `ERR` after the
script where rust refuses it. The expression is the one `decode_consensus`
returns, with its `pk_h` keys filled in by `substitute_raw_pkh`, and it counts
as sane when it passes `validate(&Ctx::SANE)`, which is what `decode` checks.
The scripts are:

- the scripts of `scripts_from_rust*.tsv` that decode to another expression
  than the one they were built from;
- the variants of a script of those files, with one opcode (never a push)
  replaced, removed or added, that rust decodes;
- one in 115 of those variants that rust refuses.

Core's `decodescript` at `e5c0f0b3eea` returns the same expression for every
sane P2WSH script among them that has no `pk_h`, whose key it cannot find
without a key provider. For every sane script among them, Tapscript and `pk_h`
included, Core's `deriveaddresses` gives the descriptor of the decoded
expression, in `wsh()` or in `tr()` under the NUMS internal key of BIP341, the
address of the script itself.

The harness that generates both files and runs these comparisons with Core is in
the `miniscript-decoder-vectors` branch of https://github.com/jeanpablojp/btcd.

`tests_from_core.tsv` holds the fixed tests of `src/test/miniscript_tests.cpp`
in Bitcoin Core `e5c0f0b3eea` (MIT), one per line, with the expression, its
P2WSH script, its Tapscript script and the modes of the test without their
`TESTMODE_` prefix. A script is `?` where the test gives none, and `=` where the
Tapscript script is the P2WSH one. The harness branch extracts them as well.

`compiled_from_rust.tsv` lists policies with what rust-miniscript at `698b97f`
compiles them to. A line holds the policy, then the expression in P2WSH and the
one in P2TR, with `ERR` in place of an expression where rust refuses the
policy. The policies are compiled as `Concrete<String>`, so a key is a plain
name. They are a sample of the 31,298 policies the harness compiles with both
compilers. The 13.1.0 release, whose compiler has been reworked since, compiles
every one of them to the same expression. The policies are:

- the policy of every expression of `scripts_from_rust*.tsv`, with its `and`,
  `or` and `thresh` kept and a name of its own for every key, on its own and
  under one more key, each with and without random weights on its `or`s;
- random policies of up to 12 conditions;
- thresholds and chains of `and` and of `or` over many keys, which reach the
  limits of the contexts.

In P2WSH the two compilers return the same expression for 19,122 of them and
both refuse 12,175. The one left is a `thresh` of 100 keys that needs them all:
its 100 signatures are the most witness elements a P2WSH spend may have, and
rust counts the script as one more and refuses it. In P2TR they return the same
expression for 19,161 and both refuse the other 12,137. The costs the two give
their expressions are the same too, except that rust counts one byte too many
for the script of a `multi_a` of more than 16 keys of which fewer than 128 have
to sign, as if it pushed the number of keys the way `multi` does, in the 181
expressions that have one. That byte can change the expression rust returns
(see the package's `README.md`), and it changes none of these.

In Legacy, where the package has no `or_i` and no `d:`, they return the same
expression for 13,278 policies and both refuse 12,522. For 5,151 the expressions
differ: rust's has an `or_i` or a `d:` in all but 53 of them, which are ties
between two expressions of the same cost. Of those with one, the expression
compiled here costs a median of 3 bytes more than rust's in 4,998 and the same
in 100, 29 of which differ only in the last bits of a float. For 346 more,
rust's expression has one of the two and the compiler finds none. For the last
one, rust's search ends over a resource limit of the context and the compiler
finds an expression.

Bitcoin Core's `getdescriptorinfo` at `e5c0f0b3eea` takes each of the 19,679
distinct expressions the compiler returns in P2WSH and P2TR, in `wsh()` or in
`tr()` under the NUMS internal key of BIP341, with a real key in place of each
name, and writes it the way `String` does.

The sample has, for every fragment and wrapper, the shortest policies whose
expression has it, then policies that compile differently in the two contexts
or only in P2TR, a random pick of the rest, and policies refused for each
reason rust gives. The harness that makes it and runs these comparisons is in
the `miniscript-compiler-vectors` branch of https://github.com/jeanpablojp/btcd.
