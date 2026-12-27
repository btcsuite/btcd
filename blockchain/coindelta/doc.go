// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

/*
Package coindelta validates how a chain of blocks spends its outputs, without
going through the blocks in order.

Block validation looks up every input in the UTXO set, so it has to follow the
chain one block at a time. This package replaces the lookup with a join. The
effect of any range of blocks on the UTXO set is a Delta: the outputs that the
range creates and leaves unspent, and the spends of outputs that were created
before it. Two deltas of adjacent ranges merge into the delta of both. The merge
matches the right side's spends with the left side's outputs, and in doing so
finds double spends. Merging is associative, so ranges can be built as their
blocks arrive, and merged in any order and on any number of cores. The delta of
a whole chain has no spends left, and its outputs are the UTXO set.

What else has to be checked about an input needs only the coin and the spend,
such as coinbase maturity, or a sum over a transaction or a block, such as fees.
Neither depends on the order of the matches. See Ledger.

# Precondition

A Delta does not remember outputs that were created and spent within its range.
That is only sound when no two transactions in the chain have the same ID. The
caller must check that no two coinbases do. Then there is no duplicate at all,
since any other transaction has the ID of an earlier one only if it spends the
same outputs, and the merges notice that. The two duplicates of mainnet are
handled by the skipCoinBase argument of Build. Package deltasync does both.

The Lean model in formal/lean/coindelta proves that the result is that of
sequential validation under this condition, and that it isn't without it. Its
vectors are replayed against this package.
*/
package coindelta
