// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package coinstore stores the set of unspent transaction outputs, the coins. It
// is meant to take the place of the key-value database that btcd keeps them in.
//
// A coin is written once, never changes, and is spent once. The store is built
// around that:
//
//   - Coins are in runs: files that are sorted by a salted hash of the outpoint
//     and never change.
//   - That a coin is spent is one bit, at the coin's position in its run. There
//     are no delete records that lookups must read and merges must carry along.
//     So the order of runs doesn't matter, and any of them can be merged at any
//     time.
//   - Every run has an index in memory of about eleven bits a coin, which is
//     also its filter. A coin that exists is found with one read, and one that
//     is spent or never existed with none.
//   - The newest blocks are in memory only, in a skew-binary list of hash
//     tables. Adding or removing a block makes a new list and leaves the old one
//     alone, so readers can keep it. Nothing is logged: the caller has the
//     blocks on disk and connects the newest ones again after a restart.
//   - When enough blocks have followed, a chunk of blocks is buried: what is
//     left of its coins becomes a run, and the coins that it has spent get their
//     bits set. Most coins that are spent soon never reach a run.
//
// Core decides when to bury and what to merge. It is a pure state machine that
// takes events and returns effects, and Store carries those out.
//
// Files are written and synced before the manifest names them, and the manifest
// is replaced by a rename. So the store on disk is always the one after some
// block, which Buried returns.
package coinstore
