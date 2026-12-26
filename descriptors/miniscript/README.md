# miniscript

Miniscript as specified in BIP379: parse an expression, analyze it, build its
script, decode a script back into its expression, compile a spending policy
into an expression, and produce a non-malleable satisfaction. Used by the
[`descriptors`](../README.md) package, but usable on its own.

## What is supported

**Every BIP379 fragment and wrapper**, plus `multi_a()` (BIP387) and
`sortedmulti_a()` (BIP387), including the syntactic sugar (`pk`, `pkh`, `and_n`,
`t:`, `l:`, `u:`). `sortedmulti_a()` is only accepted as the whole expression,
since BIP387 defines it as a whole `tr()` leaf and not as a miniscript fragment,
as Core does.

**Three script contexts**, which decide the allowed fragments, the key
serialization and the resource limits:

| Context | Keys | Multisig | Script size | Ops | Other limits |
|---------|------|----------|-------------|-----|--------------|
| `P2WSH` | 33-byte compressed | `multi`, ≤ 20 keys | ≤ 3600 | ≤ 201 | ≤ 100 witness elements, ≤ 1000 stack elements |
| `P2TR` | 32-byte x-only | `multi_a`/`sortedmulti_a`, ≤ 294 keys | ≤ 10000 | - | ≤ 1000 stack elements |
| `Legacy` | 33-byte compressed | `multi`, ≤ 20 keys | ≤ 520 | ≤ 201 | ≤ 1650 byte scriptSig, no `or_i`, no `d:` |

**Analysis**: the correctness type system (`B`/`V`/`K`/`W` plus the
`zondumsfe` properties), malleability, timelock mixing, script size, op count,
witness element count, execution stack peak and satisfaction size - the whole
static analysis BIP379 describes.

**Script decoding**: `Decode` and `DecodeInsane` turn the script of an
expression back into the expression, in any of the three contexts, the way
Core's decoder does in the two it has. Where several expressions have the same
script, such as `c:and_v(X,Y)` and `and_v(X,c:Y)`, they return the one Core
returns. A `pk_h` script only holds the HASH160 of its key, so the caller has
to supply the key through `KeySource`, as Core asks its key provider for it.
`DecodeInsane` skips the sanity checks like `ParseInsane`, but unlike it
requires a valid top level, which `IsValidTopLevel` checks. The expression must
be of type `B`, as Core and rust require of a script they decode, and its
script must fit the size limit of the context, as Core's decoder requires.
`String` writes an expression the way Core's `ToString` does.

**Policy compilation**: `CompilePolicy` turns a spending policy, such as
`or(99@pk(A),1@and(pk(B),older(144)))`, into the cheapest expression it finds
for it, in any of the three contexts. A policy is written with `pk`, `after`,
`older`, the four hashes, `and`, `or` and `thresh`, and a branch of an `or` can
carry a weight that says how much more often it is the one a spend takes. This
is the language of rust-miniscript's compiler and of the one at
https://bitcoin.sipa.be/miniscript. The search is a port of rust-miniscript's,
and in P2WSH and P2TR it returns the expression rust-miniscript returns, but
for the differences listed below.

**API**: `Parse`, `ParseInsane`, `Decode`, `DecodeInsane`, `CompilePolicy`, and
on the resulting `AST`: `Script`, `String`, `Satisfy`, `Keys`, `ApplyVars`,
`AllowDuplicateKeys`, `Clone`, `Lift`, `DrawTree`, `IsSane`, `IsValidTopLevel`,
`ScriptLen`, `MaxSatisfactionSize`, `MaxSatisfactionWitnessElements`.

## What is not supported

- **No compilation into a `tr()` tree.** A policy compiles into one
  expression, which in P2TR is one leaf. rust-miniscript's `compile_tr` also
  picks an internal key and spreads the branches of a policy over the leaves of
  a tree, which is not implemented.
- **Keys are opaque.** A key argument is an identifier until `ApplyVars`
  substitutes bytes for it, and only its length is checked; whether it is a
  valid curve point is the caller's business. The same goes for the keys of a
  decoded script, which `KeySource.Name` can refuse. Core's decoder refuses a
  33-byte key that does not start with 02 or 03, and rust-miniscript any key
  that is not a point.

## Divergences worth knowing

- **`Parse` is sane by default.** It rejects expressions that are malleable,
  need no signature, are not a valid top level, mix timelock kinds, repeat a
  public key, exceed a resource limit, or have no satisfaction at all - almost
  the set rust-miniscript's `from_str` enforces through `Ctx::SANE`, which
  leaves the last one to the caller (`allow_unsatisfiable`), while Core checks
  it next to its own sanity check. `ParseInsane` runs the analysis without any
  of them, for inspecting an expression that is known not to be sane.
- **The key of a decoded `pk_h` has to be known.** rust-miniscript decodes the
  `pk_h` of a key it does not know into a node of its own that holds only the
  hash (`RawPkH`), for the key to be filled in later. The package has no such
  node, and like Core, which asks its key provider and fails without the key,
  `Decode` fails on a `pk_h` whose key `KeySource.LookupPubKey` cannot find.
- **The Tapscript script size limit is 10000 bytes**, not the block weight.
  Tapscript imposes no script size limit of its own, but the script builder
  cannot emit more, so the parse-time limit is what can actually be built rather
  than a limit that would let an expression parse and never compile. Core
  bounds a leaf by what fits into a standard transaction (about 330 KB)
  instead. One consequence is that `multi_a` and `sortedmulti_a` take at most
  294 keys here, while BIP387 and Core allow 999.
- **Nesting stops at 402 levels**, with each wrapper counted as a level. This is
  rust-miniscript's limit; Core has none.
- **The package counts a level more than rust toward the nesting limit in some
  expressions.** rust applies the limit of 402 to the height of the tree, the
  levels below its root, where `pk(K)` is `c:pk_k(K)`, two levels. The package
  counts the root as a level and `pk(K)` as one, so the two counts agree where a
  `pk` or a `pkh` is at the deepest level, and the package's is one more where
  neither is. `and_v(v:pk(A),and_v(v:older(144),...,older(144)))` with 401
  `and_v` parses in rust-miniscript and not here.
- **A long chain of `and_v` does not decode.** The decoder nests a chain of
  `and_v` to the left, as Core does, so a chain of about 400 of them decodes
  into a tree deeper than the nesting limit of 402 and is refused, as
  rust-miniscript refuses it. Core decodes it, and `Parse` takes an expression
  of the same script that nests the chain in a balanced way, as BIP379's
  Tapscript stack limit vector does.
- **The P2WSH witness element limit excludes the witness script.** BIP379 and
  Core count only the elements a satisfaction pushes (`policy.cpp:312` in Core
  `c4fbd3c7211`), so a satisfaction of exactly 100 elements is standard. rust
  compares a count that includes the witness script against the same limit
  (`Segwitv0::check_local_policy_validity`), and so rejects such an expression
  one element early.
- **The Legacy scriptSig limit includes the redeem script.** Core applies its
  limit of 1650 bytes to the whole scriptSig (`policy.cpp:127` in Core
  `c4fbd3c7211`), which ends with the push of the redeem script, and the package
  does the same. rust compares only the satisfaction against it
  (`Legacy::check_local_policy_validity`), and so takes expressions whose
  scriptSig is too large to relay.
- **The `d:` wrapper is unit in Tapscript.** MINIMALIF is a consensus rule
  there, so the only element that satisfies the `OP_IF` of a `d:` is the single
  byte `0x01`, which is what "(Tapscript only) u" in BIP379's correctness table
  means and what Core does (`miniscript.cpp:119` in Core `c4fbd3c7211`).
  rust-miniscript's type checker knows no script context, so it never assigns
  the property and rejects Tapscript expressions whose parent fragment requires
  it, such as `andor(dv:older(1),pk(A),pk(B))`.
- **The `Legacy` context is a rust concept.** Core does not accept miniscript
  inside `sh()` at all (`descriptor.cpp:2682` in Core `c4fbd3c7211`). Where the
  context exists here, it mirrors rust's: `or_i` and `d:` are rejected because
  an `OP_IF` argument is not required to be minimally encoded outside segwit, so
  a third party could malleate the branch selector. Unlike rust's, it takes
  compressed keys only.
- **A `Legacy` satisfaction can be nonstandard.** Before a signature is checked,
  it is deleted from a legacy script, and an empty signature matches an `OP_0`.
  A satisfaction that leaves a key or a `multi` unsigned is therefore valid but
  not relayed (`SCRIPT_VERIFY_CONST_SCRIPTCODE`) if the script contains an
  `OP_0`, as the one of `or_d(andor(multi(2,A,B,C),pkh(D),0),multi(2,E,F,G))`
  does. Neither `Parse` nor `Satisfy` checks for this. Segwit scripts are not
  affected.
- **The execution stack model is Core's, not rust's.** The peak number of
  stack and altstack elements a satisfaction reaches, which the 1000-element
  limit applies to, is computed as Core does: from the net stack effect and the
  peak of each fragment, so a witness element consumed before the peak is not
  counted twice. rust's value is an order-dependent conservative estimate for
  `thresh`, and one respectively two elements short of the peak for `or_d`
  (the `OP_IFDUP` of a satisfied first branch) and `multi` (the `<k>` and `<n>`
  around its keys). The differential test does not compare it. Every other
  computed property matches rust exactly.
- **A malleable expression carries no malleability properties.** The "s", "f"
  and "e" properties describe an expression only if it meets the malleability
  requirement of every fragment it is built from, so the type of a malleable
  expression reports none of the three, as BIP379 states below its malleability
  table. rust-miniscript does the same since
  rust-bitcoin/rust-miniscript#1037, which is also where the types in
  `testdata/*.txt` come from. Core still reports the three.
- **Malleability propagation differs in one corner.** The satisfaction type has
  no equivalent of rust's "impossible versus unavailable" distinction, so the
  malleable flag of a non-sane threshold branch without a signature can differ.
  Sane expressions are unaffected, and no satisfaction this produces is invalid.
- **The compiler does not count on the Tapscript `d:` being unit.** An
  expression that needs it does not parse in rust-miniscript (see above), so
  the compiler never returns one, and what it compiles for P2TR is valid there
  too. Of the 19,161 policies of the comparison in `testdata/README.md` that
  compile in P2TR, 286 would come out cheaper with it, by 2 bytes at most.
- **In `Legacy` the compiler does without `or_i` and `d:`**, which the package
  refuses there. In rust-miniscript at `698b97f`, the compiler returns
  expressions with both for its Legacy context, where its own parser refuses
  them since rust-bitcoin/rust-miniscript#957. Where rust's expression has
  neither and its scriptSig fits the package's limit (above), the one compiled
  here costs the same, and but for a few ties it is the same expression. Where
  rust's has one of them, the expression here costs a few bytes more, sometimes
  the same, or there is none, as for a `thresh` that does not need all of its
  sub policies and has a time lock among them.
- **The compiler gives up on `or`s nested too deep.** Every `or` nested in
  another doubles the work of the search, in rust-miniscript's compiler as in
  this one. A step of the search compiles one sub policy for one pair of
  probabilities, and `or(or(or(pk(A),pk(B)),pk(C)),pk(D))` continued to 16 keys
  takes over a hundred thousand steps, and each key more twice as many again.
  `CompilePolicy` returns an error after 10,000 steps, which a chain of 12 keys
  stays under and one of 13 does not, where rust-miniscript runs on. Of the
  policies of the comparison in `testdata/README.md`, 999 in a thousand take
  fewer than 430 steps. One of many keys written as `thresh(1,...)` does not
  nest: eight keys take 17 steps that way and 509 as a chain.
- **The compiler has the limits of rust-miniscript's search.** It picks every
  sub expression by its cost alone and does not go back when the expression they
  add up to breaks a resource limit of the context, so it can fail on a policy
  that has an expression within the limits. `thresh(2,...)` over 21 keys is one
  in P2WSH: the cheapest sub expression for each key is `jtv:pkh(K)`, and 21 of
  those run more than 201 opcodes, which 21 of `pk(K)` would not. Where the
  limits of the package differ from rust's (above), the compiler follows the
  package. It compiles a policy whose satisfaction has exactly 100 witness
  elements in P2WSH, which rust-miniscript refuses, and refuses one whose
  Tapscript leaf would take more than 10,000 bytes, such as `thresh(150,...)`
  over 300 keys, which rust-miniscript compiles. In Legacy it returns no
  expression for `or(99@pk(Z),1@thresh(13,pk(K0),...,pk(K12)))`, whose
  expression in rust-miniscript takes a scriptSig of 1758 bytes with its redeem
  script. In P2TR it has none for `and(pk(A),X)`, with X an `and` of 401
  `older(144)` nested to the right, where rust-miniscript returns the expression
  of 401 `and_v` above. A candidate of 100 elements can also change the result
  where rust's has fewer. It can cost less and win, or take the place of a
  candidate of 99 elements and leave nothing that fits once an expression around
  it adds a signature:
  `and(pk(R),and(thresh(97,...),or(10@pk(Y),1000@older(144))))` over 97 keys
  compiles in rust-miniscript and not here.
- **A `thresh` that needs all of its sub policies compiles as their `and`**,
  as in rust-miniscript. rust-miniscript first builds the `thresh` fragment as
  for any other threshold, though, and fails when that finds nothing within
  the limits of the context, even where the `and` fits. `thresh(2,pk(A),X)`
  with X an `and` of 50 hashes is such a policy in P2WSH: it compiles here to
  an `and` of exactly the 201 opcodes the context allows.
- **An expression that nests more than 402 levels deep does not compile.** In
  P2TR, where no other limit stops it first, that is the case for a `thresh`
  of 202 keys or more that needs them all, whose `and` nests that deep, and
  for the same `and` written out nested to the left. rust-miniscript returns
  both expressions, and its own parser refuses them.
- **rust-miniscript counts the script of a `multi_a` of more than 16 keys one
  byte too long** when fewer than 128 of them have to sign. That byte can
  decide between two expressions, and where it does, the compiler returns the
  `multi_a` and rust-miniscript another expression, which costs up to a byte
  more. `or(1@or(pk(Y),pk(Z)),2@thresh(1,...))` over 18 keys is one.
- **A policy is read like an expression.** A number may have leading zeros,
  which rust-miniscript's policies refuse, and keys and hashes are identifiers
  that nothing looks into. There is no `UNSATISFIABLE` and no `TRIVIAL`, which
  rust-miniscript's policies have for building `tr()` trees.

## Testing

The package is checked against rust-miniscript by differential tests over about
8,200 expressions per context: the compared structural properties
(`testdata/props_from_rust*.tsv`) and the byte-exact script encoding
(`testdata/scripts_from_rust*.tsv`), plus parse agreement over roughly 13,700
expressions. The corpora from rust's own test suite (`testdata/*.txt`) cover
valid, invalid, malleable and timelock-conflicting expressions with their
expected types. `execute_test.go` and `tap_test.go` run real spends through the
btcd script engine, `TestSpendCorpus` does so for every satisfiable expression
of the differential corpora in all three contexts, and `FuzzParse` fuzzes the
parser and every downstream pass.
See [`testdata/README.md`](testdata/README.md) for how the corpora were
generated; they have since been contributed upstream as BIP379's test vectors.

The decoder is checked on the script of every corpus expression, those of
`testdata/*.txt` included, in each context that parses it, on BIP379's limit
vectors (`testdata/limits*.txt`) and on the fixed tests of Core's
`miniscript_tests.cpp` (`testdata/tests_from_core.tsv`), against what
rust-miniscript decodes about 2,200 scripts to
(`testdata/decoded_from_rust*.tsv`, which include variants of the corpus
scripts with an opcode changed), and by `FuzzDecode`.

The compiler is checked against what rust-miniscript compiles the 648 policies
of `testdata/compiled_from_rust.tsv` to, a sample of the 31,298 that
[`testdata/README.md`](testdata/README.md) reports on. In P2WSH and in P2TR it
has to return rust's expression for each of them, and every expression it
returns, in Legacy too, has to lift to its policy. `TestCompileSemanticSpending`
spends the scripts of compiled policies in the btcd script engine, with every
subset of their keys and with time locks met and not met, and a spend has to go
through exactly when the policy allows it. `FuzzCompilePolicy` holds whatever
compiles to the same properties.
