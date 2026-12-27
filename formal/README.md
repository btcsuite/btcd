# Formal models

These models cover the parts of the parallel sync where a mistake would be hard
to find by testing. Each directory has a `check.sh` that runs everything and
fails if an outcome differs from the one that is checked in.

## `lean/coindelta`: the coin join

Lean 4 proofs about `blockchain/coindelta`, without `sorry`. The axioms that
each theorem uses are in `axioms.txt`. Run `check.sh` with `lake` in the path.

| Theorem | What it says |
| --- | --- |
| `complete` | Every split of a valid chain, merged in every order that keeps neighbors together, succeeds, and reports the same matches as sequential validation. |
| `sound` | If the merges of a chain that creates each outpoint at most once succeed and leave no spend, the chain is valid. |
| `unsound_without_uniqueness` | The condition is needed: an example that creates an outpoint twice is accepted. |
| `delta_decides` | Both directions, for a whole chain with many outpoints. |
| `early` | `Store.Resolve` finds the match that the merge would have found. |
| `no_overdraft` | If the merges succeed and leave no spend, no prefix of the chain spends an outpoint more often than it creates it, however often it is created. |
| `ids_unique`, `accepted_valid` | If the merges succeed and no two coinbases have the same ID, no two transactions do, and the chain is valid. |
| `check_unique` | Two coinbases with the same ID are found by comparing those from before BIP 34 with each other, and with the one block whose height they start with. |
| `skip_overwritten` | A coinbase that was overwritten before anything spent it can be left out. `skip_needs_unspent` shows that the condition is needed. |
| `ledger_order` | The limit on the sum of a transaction's inputs doesn't depend on the order in which they are added. |
| `resume_decides` | A run that starts from saved deltas, and merges the rest in any order, accepts the same chains and ends with the same coins as one without a crash. |
| `resume_matches` | The matches in the logs, for each saved delta, and those that the later run reports are together those of a run without a crash. |
| `stale` | A match that an earlier run has logged, but whose merge was lost, is a copy of one that counts. |

| Lean | Go |
| --- | --- |
| `Entry.mul` | `mergeShard` |
| `Entry.eval` | `Build` for the leaves, `Merge` and `Store.Merge` for the nodes |
| `Tree.coin`, `merged` | `resolveShard`, for `Store.Resolve` |
| `Tx.ops`, `chainOps` | what `Build` does with the transactions of a chain |
| `hearly`, `hclaim` in `check_unique` | the two loops of `coinBases.check` in `blockchain/deltasync` |
| `Resumed.saved` | `Engine.Restore` |
| `Resumed.kept` | the logs that `windows.restore` reads |
| `foldl` with a cap in `Ledger.lean` | `Ledger.Record` |

The proofs are about the model. `vectors.txt` connects it to the code: Lean
writes the outcome of 550 small trees of operations, and `TestLeanVectors`
replays them in Go. `Store.Resolve` isn't part of the vectors. `TestEngine`
compares it with sequential validation of random chains.

The condition that no outpoint is created twice is checked by
`deltasync.Pipeline`, on all networks. It is stricter than BIP 30, which allows
a transaction to repeat once all outputs of the first are spent. No such case is
known on mainnet. The two coinbases that were overwritten there are left out by
`BlockChain.OverwrittenCoinBases`. The proofs assume that transactions with the
same ID have the same inputs, which holds as long as nobody finds a collision of
the hash function.

## `tla/resume`: going on after a crash

A TLA+ model of the checkpoints of `blockchain/deltasync`. Run `check.sh` as
above. It takes several minutes.

Blocks arrive, become deltas and are merged, the matches go to logs, and windows
of blocks are checked, all while a checkpoint is under way in seven steps. A
crash may come between any two steps and loses everything that wasn't synced.
TLC checks for chains of four blocks that a sync only succeeds if every block
was checked with all of its coins (`Sound`), that a valid chain is never refused
(`Accepts`), that a checkpoint never names something that is gone (`Kept`), and,
for three blocks, that the sync ends (`Complete`). The tip may grow with every
restart. The eight canaries change the order of two steps, leave out a sync,
delete a file too early, or save a window that the tip cuts off as checked. Each
must fail.

| Action | Go |
| --- | --- |
| `Resume` | `Pipeline.restore` and `windows.restore` |
| `Match` | `windows.match` |
| `Merge` | `Engine.merge` with `unpin` |
| `Check` | `dispatch` and `verify` |
| `ChooseDeltas`, `ChooseWindows` | `Engine.Pin` and `windows.checked` in `Pipeline.checkpoint` |
| `SyncTheLogs`, `SyncTheStore` | `windows.sync` and `BlockStore.Sync` |
| `WriteManifest`, `SyncTheManifest` | `manifest.write` |
| `Delete` | the end of `Pipeline.checkpoint` |

The proofs in `lean/coindelta/CoinDelta/Resume.lean` say that the deltas and
logs of a checkpoint are enough. The model says that they are there. It takes for
granted that a delta file is synced before the engine knows of it, which
`fileWriter.finish` does. It doesn't have a chain that is reorganized below the
tip while the node is off. `manifest.usable` starts from scratch then.

`TestResume` copies the files at a random step, without what wasn't synced, goes
on from the copy, and compares the coins and the set of checked blocks.
`TestResumeInvalid` does the same with an invalid chain, and `TestResumeCorrupt`
changes a byte of a file.

## `tla/handoff`: moving btcd to the synced state

A TLA+ model of `blockchain/handoff.go`. Run `check.sh` as above.

Block data, spend journals and coins go into btcd's database in many
transactions. A crash loses the newest of them, at any moment. TLC checks that a
node which has opened its database always has exactly the coins of its tip and
the blocks up to it (`Sound`), and that it reaches the height of the handoff in
the end, whether it starts the handoff again or connects the blocks one by one
(`Complete`). The canaries leave out the mark on unfinished coins, write the
block index early, write the hash of the UTXO set before the tip, don't wait for
all data, let coins overtake the mark on their way to the disk, record coins
before they are written, or keep that record while the coins are deleted. Each
must fail.

| Action | Go |
| --- | --- |
| `Flush` | `dbCache.flush` in `database/ffldb` |
| `Clear`, `Open` | `New`, with `maybeRebuildUtxoSet` and `InitConsistentState` |
| `Connect` | `ProcessBlock` |
| `Start` | `NewHandoff` |
| `Store` | `StoreBlock` and `PutSpent` |
| `Mark`, `Load` | `LoadCoins` |
| `Record`, `Continue` | `coinsStored`, and `New` with `ResumeHandoff` |
| `StartBulk`, `LoadDirect` | `BulkLoad` in `database/ffldb` |
| `Commit` | `Commit` |

The model takes the synced coins to be right, which is what the other models and
proofs are about, and it takes from the database that transactions are atomic and
become durable in order, but for `BulkLoad`. `TestHandoffCrash` stops the Go code after chosen
transactions and compares what follows with a chain that connected every block.

These things are not in the model, only in tests:

- In which file a block is stored, and pruning, which deletes whole files. An
  unfinished handoff leaves blocks in any order. `TestHandoffPrune` checks that
  the last 288 blocks stay, `TestHandoffReorgBack` the same for the branch that
  a reorganization has left, and `TestHandoffPruneCrash` a crash after pruning.
- `Abort`, and a second handoff to another height without a restart in between.
  `TestHandoffPrune` and `TestHandoffOver` do both.
- A handoff that is used after its end (`TestHandoffOver`).
- Other calls that change the chain meanwhile: `InvalidateBlock`,
  `ReconsiderBlock`, `ProcessBlock` and `FlushUtxoCache` must all fail, which
  `TestHandoff` tries once.
