# descriptors

Output script descriptors as specified in BIP380 through BIP389: parse a
descriptor, derive its addresses and scripts, estimate its spending weight, lift
it to a semantic policy, and plan and complete a spend.

The miniscript engine lives in [`miniscript/`](miniscript/README.md), which has
its own notes.

## What is supported

**Script expressions**: `pk()`, `pkh()`, `wpkh()`, `sh()`, `wsh()`, `tr()` with
an arbitrary script tree, `multi()`, `sortedmulti()`, and miniscript expressions
(in `wsh()`, in `tr()` leaves, and in `sh()`, see the divergences below). Each
is accepted only in the positions its BIP allows, so `sh(sh(…))`,
`wsh(wsh(…))`, `wsh(wpkh(…))`, `tr()` outside the top level and a bare
miniscript expression are rejected at parse time.

**Key expressions**: hex public keys (33-byte compressed, 65-byte uncompressed,
32-byte x-only in `tr()`), WIF private keys, `xpub`/`xprv` with derivation
paths, `[fingerprint/path]` key origins, hardened steps, `/*` and `/*h`
wildcards, and BIP389 `<a;b;…>` multipath elements. Which serialization is valid
where follows BIP380 to BIP386: uncompressed keys in the pre-segwit positions
only, x-only inside `tr()` only.

**API**: `NewDescriptor`, `NewDescriptorInsane`, `String` and `PrivateString`
(with checksum), `Keys`, `DescType`, `MultipathLen`, `AddressAt`, `ScriptCodeAt`,
`MaxWeightToSatisfy`, `Lift`, and `PlanAt` returning a `Plan` with
`SatisfactionWeight`, `ScriptSigSize`, `WitnessSize` and `Satisfy`.

## What is not supported

| Expression | BIP | Why |
|------------|-----|-----|
| `combo()` | 384 | Stands for two or four output scripts; the API is one script per descriptor |
| `raw()`, `addr()` | 385 | No keys and no satisfaction, so most of the API is meaningless for them |
| `musig()` | 390 | Needs BIP327 key aggregation and BIP328 derivation |
| `rawtr()`, `sp()` | - | Not implemented |

Also absent, by design: no policy-to-miniscript compiler (rust-miniscript has
one), no descriptor inference from an existing script (Core's
`InferDescriptor`), no signing, and no PSBT integration - `Plan.Satisfy` takes
finished signatures and returns raw witness and scriptSig bytes.

## Divergences from Bitcoin Core and rust-miniscript

Checked against Bitcoin Core `c4fbd3c7211` and rust-miniscript `698b97f`, the
master branch rather than a release, since several of the rows below were
settled there after v13.

| Behavior | Here | Core | rust |
|----------|------|------|------|
| Bare `multi()` above 3 keys | rejected | rejected (`descriptor.cpp:2419`) | accepted |
| Miniscript inside `sh()` | accepted, compressed keys only | rejected entirely (`descriptor.cpp:2682`) | accepted, also with uncompressed keys |
| `tr()` leaf other than `pk()`, e.g. `pkh()` | accepted | accepted | accepted |
| `sh()` redeem script over 520 bytes | rejected | rejected (`descriptor.cpp:2427`) | rejected |
| Plan scriptSig size for a legacy `sh()` | counts the redeem script | n/a | excludes it, unlike its own `max_weight_to_satisfy` |
| Lifted policy display | `and(…)`, `or(…)`, `thresh(k,…)` | n/a | same string from `to_policy_syntax_string`; its `Display` uses `∧`, `∨`, `#{…} = k` |
| Miniscript with no satisfaction, e.g. `wsh(0)` | rejected, `NewDescriptorInsane` parses it | rejected (`descriptor.cpp:2685`) | accepted, and derives an address |
| `multi_a()`/`sortedmulti_a()` with 295 to 999 keys | rejected, over the 10000-byte Tapscript limit (see the miniscript README) | accepted | accepted, though its stack estimate rejects 999 |
| Repeated key in a `tr()` leaf that is a single `multi_a()`/`sortedmulti_a()` | accepted, like `multi()` | accepted (`MultiADescriptor`) | rejected |
| `sortedmulti_a()` inside a miniscript, e.g. `tr(K,n:sortedmulti_a(…))` | rejected | rejected | accepted |
| `sortedmulti()` with an uncompressed key | sorted as serialized | same | sorted by the compressed key, so the address differs |

The scriptSig row is the last of three places where rust's plan disagreed with
rust's own weight API. The other two, the witness script a `wsh()` spend
reveals and the length byte of a P2SH-wrapped segwit scriptSig, were fixed
upstream in rust-bitcoin/rust-miniscript#1046, and the reference values in
`testdata/descriptors_from_rust.tsv` carry the corrected numbers. What is left
is by design: the redeem script of a legacy `sh()` stays out of rust's template
and is supplied separately to a PSBT input, so its `Plan::satisfy` returns a
scriptSig that is not transaction-ready, while this package returns the bytes a
spend needs. The shared spending vectors exercise that distinction with signed
transactions.

The `tr()` leaf row is a divergence from the *letter of BIP386*, not from the
implementations: BIP386 says only `pk()` may appear in a tree expression, but
BIP379 and BIP387 postdate it and allow any miniscript fragment plus
`multi_a()`/`sortedmulti_a()`.

## Behavior worth knowing

- **A plan is transaction-ready.** `Plan.Satisfy` returns the witness and
  scriptSig bytes a spend needs, including every script it has to reveal: the
  witness script of a P2WSH output, the redeem script of a P2SH one, and the
  leaf script and control block of a taproot script path. `WitnessSize`,
  `ScriptSigSize` and `SatisfactionWeight` account for those scripts and their
  serialization prefixes. Signature sizes are estimates: 72 bytes for ECDSA,
  and the advertised 64 or 65 bytes for Schnorr.
- **Completion preserves the selected path.** `Plan.Satisfy` fills the plan's
  chosen signatures and preimages. Additional data cannot change its branch
  or multisig subset; missing required data fails even if another path could
  spend the descriptor.
- **A plan for a miniscript inside `sh()` can be valid but nonstandard.** If the
  redeem script contains an `OP_0`, a spend that checks an empty signature is
  not relayed, and has to reach a miner directly. The planner does not check for
  this or prefer another path; see the miniscript README. `wsh()`, `sh(wsh())`
  and `tr()` are not affected.
- **Key validity is checked at derivation, not at parse time.** A hex key of the
  right length and prefix that is not a point on the curve parses, and
  `AddressAt` is where it fails. Core rejects it at parse time. The prefix is
  checked at parse time: only 02 and 03 for a compressed key and 04 for an
  uncompressed one, so a hybrid key (06 or 07) is rejected, as in Core.
- **A hardened step needs the private extended key.** `pkh(xpub…/0h/*)` is a
  valid descriptor, but deriving from it fails; the same descriptor with an
  `xprv` derives. This matches BIP380, where such an expression is valid.
- **Private keys are only returned by `PrivateString`.** `String`, `Keys`, `Lift`
  and the key strings passed to the plan and satisfier lookups give the public
  key of an `xprv` or a WIF, as Core does. The path below an `xprv` is kept, so
  a descriptor with a hardened step there has to be stored as its
  `PrivateString` to derive addresses again.
- **The network is a parameter of derivation, not of the descriptor.**
  `AddressAt` takes the chain parameters, and the network bytes of an extended
  key or a WIF key are ignored.
- **A descriptor that parses can be paid to.** `NewDescriptor` rejects an
  expression that has no satisfaction, so no address it derives is one whose
  coins are stuck. `NewDescriptorInsane` parses such an expression anyway, for
  analyzing a script rather than receiving to it; it still has a script, an
  address and a policy, and the APIs that need a satisfaction keep failing on
  it. A miniscript that names the same public key twice is rejected too,
  however the two are written. As in Core, the keys are compared as derived on
  the first multipath path, so keys that only collide on a later path parse,
  and that path fails to derive.
- **The parsed miniscript must be sane**, i.e. non-malleable, signature-bound
  and inside every resource limit of its context. See the miniscript README.
- **Nesting is bounded**, including tap tree depth (128, BIP341), and accepted
  scripts must meet their context's resource limits. These checks do not impose
  a total input-length or CPU budget. Threshold selection uses sorting instead
  of enumerating signer subsets. Callers accepting untrusted descriptors should
  separately bound input size and processing resources.

## Testing

See [property test audit](testdata/property_tests.md) for the
independent spending models, structured fuzzers and resource benchmarks.

Besides unit tests, the package is checked against three external references:
the BIP test vectors of BIP380 to BIP389 (`testdata/bip_vectors.json`, run by
`TestBIPVectors`, which also pins down what is unsupported), a
rust-miniscript-generated corpus of descriptors with their addresses, script
codes, weights, lifted policies and plans (`testdata/descriptors_from_rust.tsv`),
and reference derivations from the descriptors-go implementation
(`testdata/derivation.json`). `TestSpendDescriptorCorpus` and
`TestSpendMiniscriptCorpus` plan and sign a spend of every descriptor and every
sane miniscript of the rust-miniscript corpora, and run it through the btcd
script engine. `FuzzNewDescriptor` fuzzes the parser and the derivation paths.

Portable planning and satisfaction fixtures in `testdata/spending_vectors.json`
are checked by `TestSpendingVectors`. They include exact stacks and sizes,
negative cases, and independently signed transactions. See
[the vector format](testdata/spending_vectors.md).
