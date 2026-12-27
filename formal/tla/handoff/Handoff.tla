------------------------------- MODULE Handoff -------------------------------
(***************************************************************************)
(* The crash safety of blockchain/handoff.go. Blocks, spend journal entries  *)
(* and coins are written in several transactions, while the chain still is   *)
(* at its genesis block, and one last transaction moves the chain to the     *)
(* tip. The database keeps committed transactions in memory for a while. It  *)
(* writes them to disk in order, so a crash loses the newest ones. Then the  *)
(* node opens the database, and either starts the handoff again, maybe with   *)
(* the coins that are there, or connects the blocks one by one. The claim is that a node that has opened its       *)
(* database never uses a wrong UTXO set, and that it can always finish.      *)
(***************************************************************************)
EXTENDS Integers

CONSTANTS
    Tip,         \* The height of the handoff.
    MarkCoins,   \* The first transaction with coins marks the set unusable.
    IndexLast,   \* The block index is written by the last transaction only.
    Atomic,      \* The tip is written together with the hash of the set, and
                 \* not after it.
    FlushFirst,  \* Coins bypass the cache of the database only after it has
                 \* been flushed.
    Verified,    \* The last transaction waits for all blocks and coins.
    RecordAfter, \* Coins are recorded as written after they are.
    ClearRecord  \* The record goes with the first coin that is deleted.

Heights == 1..Tip

(* Block h creates coin h, and block h > 2 spends coin h - 2. *)
CoinsAt(h) == {c \in {h - 1, h} : c > 0}
Clearing == Tip + 1

VARIABLES
    mem,    \* The database as a transaction sees it.
    disk,   \* The database after a crash.
    mode,   \* "closed", "idle" or "handoff".
    loaded, \* The coins that this handoff has written.
    direct  \* Whether BulkLoad may write coins to the disk.

vars == <<mem, disk, mode, loaded, direct>>

(* best is the height of the chain, and utxoAt the height that the coins are *)
(* said to belong to. The coins in record are said to be written.            *)
Empty == [blocks |-> {}, index |-> {}, coins |-> {}, best |-> 0, utxoAt |-> 0,
          record |-> {}]

Init ==
    /\ mem = Empty
    /\ disk = Empty
    /\ mode = "closed"
    /\ loaded = {}
    /\ direct = FALSE

(* dbCache.flush. *)
Flush ==
    /\ disk # mem
    /\ disk' = mem
    /\ UNCHANGED <<mem, mode, loaded, direct>>

Crash ==
    /\ mem' = disk
    /\ mode' = "closed"
    /\ loaded' = {}
    /\ direct' = FALSE
    /\ UNCHANGED disk

(* New with maybeRebuildUtxoSet and InitConsistentState. The set is emptied   *)
(* in several transactions, of which only the last changes the mark. A set    *)
(* that is behind the chain is replayed.                                      *)
Clear ==
    /\ mode = "closed"
    /\ mem.utxoAt = Clearing
    /\ \/ \E c \in mem.coins :
             mem' = [mem EXCEPT !.coins = @ \ {c},
                                !.record = IF ClearRecord THEN {} ELSE @]
       \/ /\ mem.coins = {}
          /\ mem' = [mem EXCEPT !.utxoAt = 0, !.record = {}]
    /\ UNCHANGED <<disk, mode, loaded, direct>>

Open ==
    /\ mode = "closed"
    /\ mem.utxoAt # Clearing
    /\ IF mem.utxoAt < mem.best
       THEN mem' = [mem EXCEPT !.utxoAt = mem.best,
                    !.coins = {c \in @ \cup (mem.utxoAt + 1)..mem.best :
                               c \notin mem.utxoAt - 1..mem.best - 2}]
       ELSE mem' = mem
    /\ mode' = "idle"
    /\ UNCHANGED <<disk, loaded, direct>>

(* ProcessBlock. A block in the index is taken for a duplicate. *)
Connect ==
    /\ mode = "idle"
    /\ mem.best < Tip
    /\ mem.best + 1 \notin mem.index
    /\ LET h == mem.best + 1 IN
        mem' = [blocks |-> mem.blocks \cup {h}, index |-> mem.index \cup {h},
                coins |-> (mem.coins \ {h - 2}) \cup {h},
                best |-> h, utxoAt |-> h, record |-> mem.record]
    /\ UNCHANGED <<disk, mode, loaded, direct>>

(* NewHandoff. *)
Start ==
    /\ mode = "idle"
    /\ mem.best = 0
    /\ mem.coins = {}
    /\ mode' = "handoff"
    /\ UNCHANGED <<mem, disk, loaded, direct>>

(* New with ResumeHandoff, and then NewHandoff for the same tip. *)
Continue ==
    /\ mode = "closed"
    /\ mem.utxoAt = Clearing
    /\ mem.best = 0
    /\ mem.record # {}
    /\ mode' = "handoff"
    /\ loaded' = mem.record
    /\ UNCHANGED <<mem, disk, direct>>

(* StoreBlock and PutSpent, in any order. *)
Store(h) ==
    /\ mode = "handoff"
    /\ h \notin mem.blocks
    /\ mem' = [mem EXCEPT !.blocks = @ \cup {h},
                          !.index = IF IndexLast THEN @ ELSE @ \cup {h}]
    /\ UNCHANGED <<disk, mode, loaded, direct>>

(* LoadCoins, which runs along with Store. If a block turns out to be invalid, *)
(* the handoff ends, which is a Crash that loses nothing.                     *)
Mark ==
    /\ mode = "handoff"
    /\ MarkCoins
    /\ mem.utxoAt = 0
    /\ mem' = [mem EXCEPT !.utxoAt = Clearing]
    /\ UNCHANGED <<disk, mode, loaded, direct>>

Load(c) ==
    /\ mode = "handoff"
    /\ MarkCoins => mem.utxoAt = Clearing
    /\ c \in CoinsAt(Tip) \ loaded
    /\ mem' = [mem EXCEPT !.coins = @ \cup {c}]
    /\ loaded' = loaded \cup {c}
    /\ UNCHANGED <<disk, mode, direct>>

(* BulkLoad, which LoadCoins uses if the database has it. It flushes the      *)
(* cache, and then writes to the disk, ahead of transactions that are still   *)
(* in the cache.                                                              *)
StartBulk ==
    /\ mode = "handoff"
    /\ ~direct
    /\ MarkCoins => mem.utxoAt = Clearing
    /\ direct' = TRUE
    /\ disk' = IF FlushFirst THEN mem ELSE disk
    /\ UNCHANGED <<mem, mode, loaded>>

LoadDirect(c) ==
    /\ mode = "handoff"
    /\ direct
    /\ c \in CoinsAt(Tip) \ loaded
    /\ mem' = [mem EXCEPT !.coins = @ \cup {c}]
    /\ disk' = [disk EXCEPT !.coins = @ \cup {c}]
    /\ loaded' = loaded \cup {c}
    /\ UNCHANGED <<mode, direct>>

(* coinsStored. *)
Record ==
    /\ mode = "handoff"
    /\ MarkCoins => mem.utxoAt = Clearing
    /\ \E c \in CoinsAt(Tip) :
        /\ c \in loaded \/ ~RecordAfter
        /\ mem' = [mem EXCEPT !.record = @ \cup {c}]
    /\ mem' # mem
    /\ UNCHANGED <<disk, mode, loaded, direct>>

Ready == Verified => mem.blocks = Heights /\ loaded = CoinsAt(Tip)

(* Commit. *)
Commit ==
    /\ mode = "handoff"
    /\ Ready
    /\ IF Atomic \/ mem.utxoAt = Tip
       THEN /\ mem' = [mem EXCEPT !.index = Heights, !.best = Tip,
                                  !.utxoAt = Tip, !.record = {}]
            /\ mode' = "idle"
       ELSE /\ mem' = [mem EXCEPT !.utxoAt = Tip]
            /\ mode' = mode
    /\ UNCHANGED <<disk, loaded, direct>>

Handoff == Start \/ Continue \/ Mark \/ StartBulk \/ Record \/ Commit
           \/ \E h \in Heights : Store(h) \/ Load(h) \/ LoadDirect(h)

Next == Flush \/ Crash \/ Clear \/ Open \/ Connect \/ Handoff

(* Crashes stop some day, and then the node goes on. *)
Fairness == WF_vars(Clear \/ Open \/ Connect \/ Handoff)

Spec == Init /\ [][Next]_vars /\ Fairness /\ <>[][~Crash]_vars

(* A running node has the coins of its tip, and every block up to it. *)
Sound ==
    mode = "idle" =>
        /\ mem.utxoAt = mem.best
        /\ mem.coins = CoinsAt(mem.best)
        /\ 1..mem.best \subseteq mem.blocks

(* The node reaches the tip. *)
Complete == <>[](mode = "idle" /\ mem.best = Tip)
=============================================================================
