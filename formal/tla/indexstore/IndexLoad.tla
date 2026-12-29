----------------------------- MODULE IndexLoad -----------------------------
(***************************************************************************)
(* How the index store is filled by the fast sync, which may be started    *)
(* again with or without the store, and may follow another chain then.     *)
(*                                                                         *)
(* There are two chains. They share the blocks below Fork. A block is its  *)
(* height and the chain it is from. The sync brings blocks in any order,   *)
(* and remembers which ones it has done, but whether the store was in use  *)
(* isn't remembered. So a sync with the store may leave out blocks that an *)
(* earlier one has done without it.                                        *)
(*                                                                         *)
(* In the end the node starts, after a complete sync or after one that was *)
(* given up. It compares the store with its chain, cuts it and adds what   *)
(* is missing. Reorganizations after that are in IndexStore.tla.           *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Height,    \* the length of both chains
    Fork,      \* the first height at which they differ
    MaxStarts,

    \* Each of these switches off one rule if it is FALSE.
    CompareAll,   \* the start compares all blocks, not from the newest one down
    CompareDone   \* the end of a sync compares all blocks

VARIABLES
    phase,    \* "off", "sync" or "node"
    chain,    \* the chain that is followed
    on,       \* whether the store is in use
    top,      \* the height of the node's chain
    store,    \* height -> the chain of the block that the store has, or None
    disk,     \* the same, for what a crash leaves
    spoiled,  \* whether a block of another chain was noticed
    done,     \* the blocks that the sync remembers, with their chains
    starts

vars == <<phase, chain, on, top, store, disk, spoiled, done, starts>>

Chains == {"a", "b"}
None == "none"
Heights == 1..Height
Empty == [h \in Heights |-> None]
Block(c, h) == IF h < Fork THEN "a" ELSE c

Init ==
    /\ phase = "off" /\ chain = "a" /\ on = FALSE /\ top = 0
    /\ store = Empty /\ disk = Empty /\ spoiled = FALSE
    /\ done = {} /\ starts = 0

StartSync ==
    /\ phase = "off" /\ starts < MaxStarts
    /\ phase' = "sync" /\ starts' = starts + 1
    /\ chain' \in Chains /\ on' \in BOOLEAN
    /\ store' = disk /\ spoiled' = FALSE
    /\ UNCHANGED <<top, disk, done>>

Add(h) ==
    /\ phase = "sync" /\ <<h, Block(chain, h)>> \notin done
    /\ done' = done \cup {<<h, Block(chain, h)>>}
    /\ IF on /\ ~spoiled
       THEN IF store[h] = None
            THEN /\ store' = [store EXCEPT ![h] = Block(chain, h)]
                 /\ UNCHANGED spoiled
            ELSE /\ spoiled' = (store[h] # Block(chain, h))
                 /\ UNCHANGED store
       ELSE UNCHANGED <<store, spoiled>>
    /\ UNCHANGED <<phase, chain, on, top, disk, starts>>

(* A run is written, of any blocks. *)
Write(h) ==
    /\ phase = "sync" /\ on /\ disk[h] # store[h]
    /\ disk' = [disk EXCEPT ![h] = store[h]]
    /\ UNCHANGED <<phase, chain, on, top, store, spoiled, done, starts>>

(* What the sync remembers was synced after the store. So a crash keeps no *)
(* block that the store has lost, but it may forget any that were done.    *)
Crash ==
    /\ phase = "sync" /\ phase' = "off"
    /\ done' \in {d \in SUBSET done :
        on => \A b \in d : store[b[1]] = None \/ disk[b[1]] = store[b[1]]}
    /\ UNCHANGED <<chain, on, top, store, disk, spoiled, starts>>

(* The sync is complete. Without the store, it is left as it is.           *)
Finish ==
    /\ phase = "sync" /\ \A h \in Heights : <<h, Block(chain, h)>> \in done
    /\ LET wrong == \/ spoiled
                    \/ /\ CompareDone
                       /\ \E h \in Heights :
                            store[h] \notin {None, Block(chain, h)}
       IN disk' = IF ~on THEN disk ELSE IF wrong THEN Empty ELSE store
    /\ phase' = "synced" /\ top' = Height
    /\ UNCHANGED <<chain, on, store, spoiled, done, starts>>

(* The normal sync takes over from a failed one, on any chain.             *)
GiveUp ==
    /\ phase = "off" /\ phase' = "synced"
    /\ chain' \in Chains /\ top' \in 0..Height
    /\ UNCHANGED <<on, store, disk, spoiled, done, starts>>

(* The blocks behind the first gap don't count.                            *)
End == CHOOSE n \in 0..Height :
    /\ \A h \in 1..n : disk[h] # None
    /\ n = Height \/ disk[n+1] = None

Min(a, b) == IF a < b THEN a ELSE b
Right(h) == disk[h] = Block(chain, h)

Keep ==
    LET n == Min(End, top) IN
    CHOOSE k \in 0..n :
        IF CompareAll
        THEN (\A h \in 1..k : Right(h)) /\ (k = n \/ ~Right(k+1))
        ELSE (k = 0 \/ Right(k)) /\ \A h \in k+1..n : ~Right(h)

StartNode ==
    /\ phase = "synced" /\ phase' = "node"
    /\ store' = [h \in Heights |->
        IF h <= Keep THEN disk[h]
        ELSE IF h <= top THEN Block(chain, h) ELSE None]
    /\ UNCHANGED <<chain, on, top, disk, spoiled, done, starts>>

Next ==
    \/ StartSync \/ Crash \/ Finish \/ GiveUp \/ StartNode
    \/ \E h \in Heights : Add(h) \/ Write(h)

Spec == Init /\ [][Next]_vars

(* A running node's store has exactly the blocks of its chain.             *)
Current ==
    phase = "node" => \A h \in Heights :
        store[h] = IF h <= top THEN Block(chain, h) ELSE None
=============================================================================
