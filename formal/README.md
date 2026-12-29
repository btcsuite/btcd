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
| `from_base` | With the coins of an older block, new blocks are valid if and only if their merges succeed and what is left merges with these coins without a spend. State and matches are those of sequential validation. |
| `base_early` | Looking up each leaf's spends in those coins, before any merge, finds the same matches. |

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
| `baseTree` | the coin store as `blockchain.TipCoins` reads it |
| `lookups` | `matchBase` in `blockchain/deltasync` |
| `mul` with the base in `from_base` | `checkBaseSpends`, and `coinstore.Store.Apply` |

The proofs are about the model. `vectors.txt` connects it to the code: Lean
writes the outcome of 550 small trees of operations, and `TestLeanVectors`
replays them in Go. `Store.Resolve` isn't part of the vectors. `TestEngine`
compares it with sequential validation of random chains. The base
isn't part of them either. The `TestCatchUp` tests in `blockchain/deltasync`
compare catching up with a chain that connected every block.

`from_base` needs that the new blocks create no outpoint that the base has.
Only a coinbase could, and `checkNewCoinBase` looks each of them up.

The condition that no outpoint is created twice is checked by
`deltasync.Pipeline`, on all networks. It is stricter than BIP 30, which allows
a transaction to repeat once all outputs of the first are spent. No such case is
known on mainnet. The two coinbases that were overwritten there are left out by
`BlockChain.OverwrittenCoinBases`. The proofs assume that transactions with the
same ID have the same inputs, which holds as long as nobody finds a collision of
the hash function.

## `tla/blockfetch`: the download

A TLA+ model of `netsync/blockfetch`. Run `check.sh` with `TLA_JAR` set to the
path of `tla2tools.jar`.

TLC checks for all behaviors of 3 blocks and 3 peers, of which one is honest,
that no block is forgotten (`Placed`), that limits hold (`WithinLimits`), and
that every block arrives in the end (`Complete`). Two of the blocks are twice as
large as expected, and the blocks in memory still stay within the budget
(`MemoryBound`), with at most one more that waits for each peer (`HeldOnce`). In
`Short.cfg`, one of the peers has the first block only. `Large.cfg` does the same
as `Main.cfg` for 4 blocks. It takes much longer and isn't part of `check.sh`.
In `Replace.cfg` and `ReplaceTwo.cfg`, any peer can be replaced for being slow, also
the only honest one.
Each `Canary_*.cfg` switches off one rule of the design, and must fail.

| Action | Go |
| --- | --- |
| `Ask`, `Assign` | `Core.request`, `Core.assign` with `Core.pick` |
| `Fits`, `Affordable` | `Core.fits`, `Core.affordable` |
| `Arrive` | `Core.arrived` |
| `Admits`, `Admit` | `Core.admits`, `Core.admit` |
| `Check` | `Core.checked` |
| `Release` | the `Released` event |
| `Stall`, `DropUseless` | `Core.tick` |
| `Forget`, `Leave` | `Core.forget`, `Core.drop` |
| `Review` | `Core.review` |
| `Reconnect` | the dialer, see below |

Four canaries are about mistakes that are easy to make. `AdmitCountsRequests` keeps
a block waiting for memory that is set aside for blocks in flight, which may be
stuck behind it on the same connection, so that nothing moves any more.
`EvictForgets` was a bug in the first version. A peer whose only request was given
up stayed stalled forever, because it had nothing left to send. The model missed
that, because its honest peers never stalled. Now they do. `ReplaceAlways` replaces a
peer although no other one has sent anything, and `NoReturn` never finds an honest
node again. Either way, the download may never end.

The model has no clock, so it says nothing about speed. Hedged requests at the end
of the chain can come at any time. The windows are constant, and the header chain
is assumed to be valid. `TestDownloadCompletes` runs the Go code against simulated
peers with clocks, windows, hedging and blocks that suddenly get larger.

## `tla/dialer`: the choice of nodes

A TLA+ model of `netsync/dialer`. Run `check.sh` as above.

TLC checks for two good nodes, five bad ones and every way to spread these over
two network groups, one of which is that of a good node, that no group gets more
connections than allowed (`GroupLimit`), and that the good nodes are connected in
the end (`Connected`). The canaries leave out the limit, and let bad connections
last forever. Both must fail.

| Action | Go |
| --- | --- |
| `Dial` | `Core.pick` with `Core.allowed` |
| `Close` | the `Closed` event |

That bad connections end is an assumption here. `netsync/blockfetch` drops peers
that are silent, that send altered blocks, or whose chain has nothing that is
missing. It also replaces the slowest peer if it has less than half of the average
speed. Bad peers can only keep their slots by sending good blocks about as fast as
the others, and need a network group for each slot.

The model says nothing about how soon a good node is chosen.
`TestManySources` measures that for a source that names thousands of bad ones.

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

## `tla/catchup`: a handoff to a chain with blocks

A TLA+ model of `blockchain/handoff.go` for a node that already has blocks and
keeps its coins in a coin store. Run `check.sh` as above.

The store isn't updated in the same transaction as the database. TLC checks that
a running node has the coins of its tip (`Sound`), that the store on disk is
never ahead of the chain on disk (`NotAhead`), that the blocks a start has to
connect are on disk (`Replayable`), and that the node gets to the tip in the end
(`Arrives`), with a crash between any two steps. The canaries move the store
before the chain, don't flush the database first, move the chain before all
blocks are stored, or change the coins and the block of the store in two steps.
Each must fail.

| Action | Go |
| --- | --- |
| `Flush` | `dbCache.flush` in `database/ffldb` |
| `Open` | `openCoins` and `replayCoins` |
| `Connect` | `ProcessBlock` |
| `Bury` | the coin store writing buried blocks |
| `Start`, `Write` | `NewHandoff`, `StoreBlock` and `PutSpent` |
| `Commit` | the transaction of `Commit` |
| `Drain`, `Apply` | `applyDelta` and `coinstore.Store.Apply` |

The model takes from `tla/coinstore` that a commit of the store is atomic, and
from `lean/coindelta` that the coins it is given are right.

## `lean/coinstore`: merges and the list of blocks

Lean 4 proofs about `blockchain/coinstore`, without `sorry`. Run `check.sh` as for
`lean/coindelta`.

| Theorem | What it says |
| --- | --- |
| `merge_keeps_coins` | After a merge, the new run has the same unspent coins as its inputs together, whichever runs they are, however they are interleaved, and whatever is spent while the merge runs. So merges need no order. |
| `mem_late` | The ranks that the first loop of `carry` collects are exactly those of the coins that were spent since. |
| `blocks_push`, `blocks_pop` | Adding a block puts it in front of the others, and removing it gives the old list back. |
| `skew_push` | Adding a block keeps the shape of a skew-binary list, whose trees grow in size, so there are only about log n of them. |
| `lookup` | Looking at one tree after another finds the newest event about an outpoint. |

| Lean | Go |
| --- | --- |
| `late`, `carried` | the two loops of `carry` |
| `Merges` | `Store.mergeRuns`, which keeps the order of each input |
| `push`, `pop` | `spine.push`, `spine.pop` |

The proofs are about the model. `TestCarry` and `TestSpine` compare the Go code with
simpler versions on random inputs. That a file has what was written, and that the
index finds it, is left to `TestStoreModel` and `TestRankIndex`.

## `tla/coinstore`: commits and recovery of the coin store

A TLA+ model of how `blockchain/coinstore` writes. Run `check.sh` as above.

Blocks are connected, disconnected, buried and undone, runs are merged, and a
reader keeps a snapshot, all at the same time. A crash may come between any two
steps. It loses what wasn't synced, and any choice of the names in the directory
that weren't. TLC checks for two coins, two blocks and all blocks that these allow
that whatever a crash leaves can be opened (`Recoverable`), that it has the coins
after some block of the node's chain (`Consistent`), that lookups see the coins
after the newest block (`Current`), that an unspent coin is in one run only
(`Once`), and that a snapshot doesn't change (`Stable`). Each of the ten canaries
leaves out one rule and must fail. `Large.cfg` has three blocks. It takes longer and
isn't part of `check.sh`.

| Action | Go |
| --- | --- |
| `StartBury` | `Store.writeCreates` and the first `Store.locate` |
| `Moved` | the second `Store.locate` in `Store.apply` |
| `StartMerge`, `Late` | `Store.mergeRuns`, `carry` |
| `ListWrite` to `Durable` | `Store.tryCommit` with `manifest.commit` |
| `Install` | `Store.install`, and the end of a burial |
| `StartUndo` | `Store.Undo` |
| `Delete` | `segFile.release` |
| `Crash` | `Open`, and the caller connecting the blocks after `Buried` |

The number of files that are ever written is bounded, so the model has at most three
tasks in a run. `TestStoreModel` runs the Go code for longer: random operations on a
file system in memory, with a crash at random steps that leaves unsynced data
missing, cut off or garbled. The model assumes that the caller has the blocks after
`Buried`, which a pruned node must keep, and that it undoes a buried block only in
the order that `Undo` asks for: the block stays part of the chain until `Undo` has
returned.

## `tla/coinset`: the coin store and the chain together

A TLA+ model of `blockchain/coinset.go`: what `--coinstore` does with a chain
whose database writes to disk only now and then. Run `check.sh` as above.

A set of coins is modeled by the block that it is the state after. Blocks on two
branches are connected, disconnected, written to disk by the store in the
background, and pruned. The option is switched on and off between starts, the coins
in the database are converted or left behind, a handoff replaces the store, and a
crash may come between any two steps. TLC checks that validation only uses the coins
after the tip (`Right`), and that the block that the store on disk belongs to is
always in the chain that a crash leaves, with all the blocks after it (`Usable`).
Each of the seven canaries leaves out one rule, or keeps too few blocks, and must
fail.

| Action | Go |
| --- | --- |
| `StartOn` | `BlockChain.openCoins`, `replayCoins` |
| `StartOff` | `InitConsistentState`, with its check of the branch |
| `Connect`, `Connected` | `connectBlock`: `prepare` and the transaction, then `connect` |
| `Disconnect`, `Disconnected` | `disconnectBlock`: `coinSet.disconnect`, then the transaction |
| `Bury`, `BuryFlush`, `Buried` | `Store.bury`, which calls `Options.BeforeBury` first |
| `Load` to `Commit` | `NewHandoff`, `buildCoinStore`, `Handoff.Commit` |

The model relies on two numbers: a pruned node has 288 blocks, and the store never
has more than 255 blocks only in memory. A rebuild from the blocks is one step.
`TestCoinStoreModel` runs the Go code next to a chain without a store, with reorgs,
kills and changes of the option at random, and `TestHandoffCoinStore` kills a
handoff.

## `tla/filterstore`: the compact filters on disk

A TLA+ model of `blockchain/filterstore`, which writes filters and records in any order
and has no log. Run `check.sh` as above.

Every place of the data file, every record and the mark reach the disk on their own at
any time after they were written, and for certain with a sync. A second goroutine may be
in the middle of a write at any time, and somebody may delete the data file between two
starts. TLC checks that a record that the store uses leads to the filter of its block
(`Right`), and that everything a sync has promised is there after a crash (`Kept`). Each
of the seven canaries leaves out one rule, and must fail. The first version of the store
didn't have the rule `ClearFirst`. The model found that old records could then come back
after the data file was deleted.

| Action | Go |
| --- | --- |
| `Take`, `Write` | `Store.write` |
| `SyncStart` to `SyncMark` | `Store.sync` |
| `Open`, `Trusted` | `openFiles` |

The comparison with the hashes of the chain in `Store.Settle` isn't part of the model.
`TestCrashes` does all of it with the Go code, on files that lose any of the sectors that
weren't synced.

## `tla/datafile`: large values in flat files

A TLA+ model of what `database/ffldb` does with `PutInFile`, which `--spendfiles` uses.
Its block files follow the same rules. Run `check.sh` as above.

Values reach the disk on their own at any time, and for certain with a sync of their
file. The metadata with the locations and the end of the files gets there in atomic
batches. TLC checks that every location leads to its value (`Right`), and that the files
end where the metadata says so (`Ends`), with commits, failed commits, deletions, pruning
and two crashes. Each of the seven canaries leaves out one rule, and must fail.

| Action | Go |
| --- | --- |
| `Put`, `Fail` | `transaction.writePendingAndCommit`, `blockStore.writeBlock` |
| `Flush` | `dbCache.flush` |
| `Prune`, `Remove` | `transaction.PruneFiles`, and the end of `writePendingAndCommit` |
| `Open` | `reconcileStore` |

A commit has one value here, and a value is written completely or not at all.
`TestFileValuesCrash` runs the Go code with random transactions and cuts the files off
at any byte that wasn't synced.

## `lean/indexstore`: runs of blocks

Lean 4 proofs about `blockchain/indexstore`, without `sorry`. Run `check.sh` as for
`lean/coindelta`. A run is modeled by its answers: for every address or hash of an ID,
the matching transactions with their slots.

| Theorem | What it says |
| --- | --- |
| `merge` | Two neighbors, of which the second is shifted, are the run that would have been made from all of their blocks. |
| `any_merges` | So the outcome of any merges that keep neighbors together depends only on the blocks. That is why a run can be made from blocks in any order. |
| `cut` | Ignoring the entries from the first removed block on is the same as having a run without the removed blocks. |
| `cut_merge` | A merge that began before a reorganization, and whose output is cut at the end, is the same as one that began afterwards. |
| `sorted` | Slots grow, so those that count are the beginning of a list. |
| `verified` | Whatever the hash function is, comparing the IDs of what a hash leads to finds exactly the transactions with the ID. |
| `page_eq`, `page_reverse` | Going through the lists of the runs gives the right page of the whole list, from either end. |

| Lean | Go |
| --- | --- |
| `width`, `size` | the groups in `buildRun`, `run.groupsOf` |
| `find p bs 0` | `buildRun`, and what `run.findTx` and `run.findAddr` return |
| `shift`, `Tree.eval` | `mergeRuns` |
| `below` | the limits in `Snapshot.Tx`, `run.countBelow` and `mergeRuns` |
| `page` | the loop at the end of `Snapshot.AddrTxs` |

Two addresses with the same 80 bits of their hashes would be taken for one. That isn't
covered by `verified`, which is only about IDs. The encoding of a run isn't modeled.
`TestStoreModel` compares all answers of random chains with those of a simple model, and
`TestStoreIndex` in `blockchain/indexers` with those of the indexes in the database.

## `tla/indexstore`: commits and recovery of the index store

A TLA+ model of how `blockchain/indexstore` writes. Run `check.sh` as above.

Blocks are connected, removed, buried and merged, and a reader keeps a snapshot, all at
the same time. A crash may come between any two steps, and takes the node back to a
chain that its database saved at any earlier time, maybe on another branch. TLC checks
that whatever a crash leaves can be opened (`Recoverable`), that lookups see exactly the
blocks of the chain (`Current`), and that a snapshot doesn't change (`Stable`). Each of
the eight canaries leaves out one rule and must fail. `Large.cfg` has longer chains and
isn't part of `check.sh`.

| Action | Go |
| --- | --- |
| `Truncate` | `Store.Truncate` up to its cut |
| `StartBury`, `StartMerge` | `Store.bury`, `Store.merge` up to the lock |
| `Merged` | the end of `Store.merge` |
| `NameSync`, `Rename`, `Install` | `Store.commit` with `manifest.commit` |
| `Delete` | `segFile.release` |
| `Crash` | `open`, and `StoreIndex.Init` in `blockchain/indexers` |

`IndexLoad.tla` in the same directory is about how the fast sync fills the store. It is
started several times, with or without the store and on either of two chains, and may
be given up. In the end a node starts, and its store must have exactly the blocks of
its chain. `StoreIndex.Init` therefore compares every block. The canaries show that
comparing from the newest one down isn't enough, not even if the end of a sync compares
all of them, because a sync without the store or one that is given up has no such end.

| Action | Go |
| --- | --- |
| `Add`, `Write` | `StoreIndex.HandoffBlock`, `Loader.Add`, `Loader.Sync` |
| `Finish` | `StoreIndex.FinishHandoff` |
| `StartNode` | `StoreIndex.Init` |
