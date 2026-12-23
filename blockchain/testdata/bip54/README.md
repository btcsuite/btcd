# BIP 54 test vectors

The files in this directory are the test vectors of
[BIP 54](https://github.com/bitcoin/bips/blob/master/bip-0054.md) (consensus
cleanup). They are unmodified copies of the files in the
[`bip-0054/test_vectors`](https://github.com/bitcoin/bips/tree/master/bip-0054/test_vectors)
directory of the BIPs repository as of commit
`b58f8ef865dfb0768a5582905e4718d0f9e03076`. The format of each file is
described in the `README.md` of that directory.

Because of their size, `sigops.json` and `timestamps.json` are compressed with
`bzip2 -9`.

The vectors are used by the tests in `bip54_vectors_test.go`.
