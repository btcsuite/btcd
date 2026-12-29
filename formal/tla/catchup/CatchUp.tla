------------------------------- MODULE CatchUp -------------------------------
(***************************************************************************)
(* The crash safety of a handoff to a chain that is past its genesis block, *)
(* see blockchain/handoff.go. The chain keeps its coins in a coin store,    *)
(* which is not updated in the same transaction as the database. The new    *)
(* blocks are written while the chain stays where it is. One transaction    *)
(* moves the chain to the tip, and then the store takes what all these      *)
(* blocks do to the coins in one step.                                      *)
(*                                                                          *)
(* The database keeps committed transactions in memory for a while, and     *)
(* writes them to disk in order. The store keeps the coins of the newest    *)
(* blocks in memory only. A node that starts again connects the blocks to   *)
(* the store that the database has and the store lacks. The claim is that a *)
(* running node has the coins of its tip, and that it can always get on.    *)
(***************************************************************************)
EXTENDS Integers

CONSTANTS
    Tip,          \* The height of the chain to sync to.
    CommitFirst,  \* The store moves after the chain has, not before.
    FlushFirst,   \* The store only moves to what the database has on disk.
    Stored,       \* The chain only moves once all new blocks are stored.
    Atomic        \* The store changes its coins and its block in one step.

Heights == 1..Tip

(* Block h creates coin h, and block h > 2 spends coin h - 2. *)
Step(coins, h) == (coins \ {h - 2}) \cup {h}
After(h) == {c \in {h - 1, h} : c > 0}

(* Whether the coins are what block h can be connected to: the coin that it *)
(* spends is there, and the one that it creates is not.                     *)
Fits(coins, h) == (h > 2 => h - 2 \in coins) /\ h \notin coins

RECURSIVE CanReplay(_, _, _)
CanReplay(coins, from, to) ==
    IF from >= to
    THEN TRUE
    ELSE Fits(coins, from + 1) /\ CanReplay(Step(coins, from + 1), from + 1, to)

(* The coins after connecting the blocks from + 1 to to to the coins. *)
RECURSIVE Replay(_, _, _)
Replay(coins, from, to) ==
    IF from >= to THEN coins ELSE Replay(Step(coins, from + 1), from + 1, to)

VARIABLES
    mem,    \* The database as a transaction sees it.
    disk,   \* The database after a crash.
    store,  \* The store on disk: the coins, and the block they are after.
    view,   \* The same as a running node sees it, with the blocks in memory.
    mode    \* "closed", "running", "catchup" or "committed".

vars == <<mem, disk, store, view, mode>>

Empty == [blocks |-> {}, best |-> 0]
NoCoins == [coins |-> {}, at |-> 0]

Init ==
    /\ mem = Empty
    /\ disk = Empty
    /\ store = NoCoins
    /\ view = NoCoins
    /\ mode = "closed"

Flush ==
    /\ disk # mem
    /\ disk' = mem
    /\ UNCHANGED <<mem, store, view, mode>>

Crash ==
    /\ mem' = disk
    /\ view' = store
    /\ mode' = "closed"
    /\ UNCHANGED <<disk, store>>

(* openCoins and replayCoins. *)
Open ==
    /\ mode = "closed"
    /\ store.at <= mem.best
    /\ (store.at + 1)..mem.best \subseteq mem.blocks
    /\ CanReplay(store.coins, store.at, mem.best)
    /\ view' = [coins |-> Replay(store.coins, store.at, mem.best),
                at |-> mem.best]
    /\ mode' = "running"
    /\ UNCHANGED <<mem, disk, store>>

(* ProcessBlock. *)
Connect ==
    /\ mode = "running"
    /\ mem.best < Tip
    /\ LET h == mem.best + 1 IN
        /\ mem' = [blocks |-> mem.blocks \cup {h}, best |-> h]
        /\ view' = [coins |-> Step(view.coins, h), at |-> h]
    /\ UNCHANGED <<disk, store, mode>>

(* The store buries blocks, after it has had the database flushed.          *)
Bury ==
    /\ mode \in {"running", "catchup", "committed"}
    /\ store.at < view.at
    /\ disk' = mem
    /\ store' = view
    /\ UNCHANGED <<mem, view, mode>>

(* NewHandoff. *)
Start ==
    /\ mode = "running"
    /\ mem.best < Tip
    /\ mode' = "catchup"
    /\ UNCHANGED <<mem, disk, store, view>>

(* StoreBlock and PutSpent, in any order. *)
Write(h) ==
    /\ mode = "catchup"
    /\ h \in (mem.best + 1)..Tip
    /\ h \notin mem.blocks
    /\ mem' = [mem EXCEPT !.blocks = @ \cup {h}]
    /\ UNCHANGED <<disk, store, view, mode>>

(* The transaction of Commit. *)
Commit ==
    /\ mode = "catchup"
    /\ Stored => (mem.best + 1)..Tip \subseteq mem.blocks
    /\ mem' = [mem EXCEPT !.best = Tip]
    /\ mode' = "committed"
    /\ UNCHANGED <<disk, store, view>>

(* Store.Apply buries the blocks in memory first. *)
Drain ==
    /\ mode = IF CommitFirst THEN "committed" ELSE "catchup"
    /\ store.at < view.at
    /\ view.at < Tip
    /\ disk' = IF FlushFirst THEN mem ELSE disk
    /\ store' = view
    /\ UNCHANGED <<mem, view, mode>>

CanApply ==
    /\ mode = IF CommitFirst THEN "committed" ELSE "catchup"
    /\ store.at = view.at
    /\ view.at < Tip
    /\ (FlushFirst /\ CommitFirst) => disk.best = Tip

Apply ==
    /\ Atomic
    /\ CanApply
    /\ store' = [coins |-> After(Tip), at |-> Tip]
    /\ view' = store'
    /\ mode' = IF mode = "committed" THEN "running" ELSE mode
    /\ UNCHANGED <<mem, disk>>

(* Without Atomic, the coins change first, and the block later. *)
ApplyCoins ==
    /\ ~Atomic
    /\ CanApply
    /\ store' = [store EXCEPT !.coins = After(Tip)]
    /\ UNCHANGED <<mem, disk, view, mode>>

ApplyBlock ==
    /\ ~Atomic
    /\ CanApply
    /\ store.coins = After(Tip)
    /\ store' = [store EXCEPT !.at = Tip]
    /\ view' = store'
    /\ mode' = IF mode = "committed" THEN "running" ELSE mode
    /\ UNCHANGED <<mem, disk>>

(* A store that was moved first leaves the chain to catch up with it. *)
CommitAfter ==
    /\ ~CommitFirst
    /\ mode = "catchup"
    /\ store.at = Tip
    /\ mem' = [mem EXCEPT !.best = Tip]
    /\ mode' = "running"
    /\ UNCHANGED <<disk, store, view>>

Work ==
    \/ Open \/ Connect \/ Start \/ Commit \/ CommitAfter
    \/ Drain \/ Apply \/ ApplyCoins \/ ApplyBlock
    \/ \E h \in Heights : Write(h)

Next == Flush \/ Crash \/ Bury \/ Work

(* Crashes stop some day, and then the node goes on. A handoff needs its    *)
(* flush before the store can move.                                         *)
Spec ==
    /\ Init
    /\ [][Next]_vars
    /\ WF_vars(Work)
    /\ WF_vars(Flush)
    /\ <>[][~Crash]_vars

(* A running node has the coins of its tip. *)
Sound ==
    mode = "running" => view.at = mem.best /\ view.coins = After(mem.best)

(* The store on disk is never ahead of the chain on disk. *)
NotAhead == store.at <= disk.best

(* The blocks that a start has to connect are on disk. *)
Replayable == (store.at + 1)..disk.best \subseteq disk.blocks

Arrives == <>[](mode = "running" /\ mem.best = Tip)
=============================================================================
