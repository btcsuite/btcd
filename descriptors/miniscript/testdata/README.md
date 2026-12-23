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
