// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package indexstore finds transactions by their ID and by the addresses that they
// involve. It is meant to take the place of the buckets that the transaction and
// address indexes of btcd have in its key-value database.
//
// The chain only grows at its end, apart from reorganizations, and the blocks
// themselves are on disk. The index is built around that:
//
//   - It is a list of runs. A run is a file that never changes and covers some
//     consecutive blocks. The positions in it count from its own first block, so
//     a run can be made without knowing anything about the blocks before it.
//   - Runs that are next to each other can be merged into one that is the same as
//     if it had been made from all of their blocks. Merges are pure functions of
//     small parts of their inputs, so they run on all cores.
//   - A transaction ID is stored as 40 bits of a salted hash, of which most are
//     implied by the place in the file. It leads to a group of up to 16
//     transactions that are next to each other in a block. The reader computes
//     their IDs, so a hash that matches by accident is noticed.
//   - A script is stored as 80 bits of a salted hash of its name, with a
//     compressed list of the transactions that involve it. The caller says what
//     the name is, which is the SHA-256 of the script for btcd.
//   - A reorganization doesn't delete anything. It lowers the number of blocks of
//     a run that count. What a run says about later ones is ignored, and gone
//     with the next merge. That needs neither the blocks that were removed nor
//     the coins that they had spent.
//   - The newest blocks are in memory only. The caller connects them again after a
//     restart.
//
// Core decides when blocks go to disk and what to merge. It is a pure state
// machine that takes events and returns effects, and Store carries those out.
package indexstore
