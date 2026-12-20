# BIP-360 (P2MR) test vectors

These files are copied unmodified from the bitcoin/bips repository, directory
`bip-0360/ref-impl/common/tests/data`, at commit
`0920e60638546bbb982dd5f2b7ad21a9f4617ea6` (BIP-360 version 0.13.0). BIP-360
is licensed BSD-3-Clause.

| File | SHA-256 |
|---|---|
| `p2mr_construction.json` | `6d14251b5812b8c1c990f473db8014aeda892bbbd7fa91659fab116e0e05cdf5` |
| `p2mr_pqc_construction.json` | `a576c784a52dcd0cf93437c2783dffd34a622cff2c4dfbc61d319eeccc16f758` |
| `p2mr_spending.json` | `99f1e3eaf672f1b19370503ac037edd191a54d95692a3aa67e0dc552794ed49e` |

The tests check each file against the digest above before using it, so an
edit to a vector file fails loudly instead of silently changing what is
tested. To update, copy the new files from the bips repository, update the
commit and the digests here and in `p2mr_vectors_test.go`.
