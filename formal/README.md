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
