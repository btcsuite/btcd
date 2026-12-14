# BIP-360 (P2MR) test vectors

These files are copied unmodified from the bitcoin/bips repository, directory
`bip-0360/ref-impl/common/tests/data`, at commit
`0eb2775bd8fffe05fabc61a6a263db0f9f503a1a` (BIP-360 version 0.12.1). BIP-360
is licensed BSD-3-Clause.

| File | SHA-256 |
|---|---|
| `p2mr_construction.json` | `ff5aa68096f02e2178c7101335a748aa5ca0ebe435e5fea8867157576d8b9ddf` |
| `p2mr_pqc_construction.json` | `a576c784a52dcd0cf93437c2783dffd34a622cff2c4dfbc61d319eeccc16f758` |
| `p2mr_spending.json` | `bca15a135e333dbde88e9f6a3f7db9dfcbc4707795ec1a95233085e7e8a3c357` |

The tests check each file against the digest above before using it, so an
edit to a vector file fails loudly instead of silently changing what is
tested. To update, copy the new files from the bips repository, update the
commit and the digests here and in `p2mr_vectors_test.go`.
