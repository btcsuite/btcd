------------------------------ MODULE CoinSet ------------------------------
(* How blockchain/coinset.go keeps a chain and its coin store together.      *)
(*                                                                           *)
(* The database commits transactions to memory, and writes all of them to    *)
(* disk at some later time. The store writes blocks to disk at times of its  *)
(* own. A set of coins is modeled by the block that it is the state after,   *)
(* since formal/tla/coinstore is about what is in the store. The option for  *)
(* the store can change at every start, and the coins in the database stay   *)
(* what they are while the store is in use.                                  *)
EXTENDS Integers

CONSTANTS
  Keep,        \* a pruned node has the blocks of this many heights
  MaxMem,      \* the store has at most this many blocks only in memory

  \* The rules. Each canary switches one off.
  FlushFirst,  \* flush the database before a block goes to the store's disk
  ConnectLate, \* connect a block to the store after the database has it
  UndoFirst,   \* disconnect one from the store before the database does
  WriteKey,    \* note which block the coins in the database belong to
  Match,       \* compare a complete store with the target of a handoff
  Branch       \* refuse coins in the database that are not of the best chain

\* Two branches: 0-1-2-3-4 and 1-5-6-7.
Blocks == 0..7
None == 99
Parent == [b \in Blocks \ {0} |-> IF b = 5 THEN 1 ELSE b - 1]
Height == [b \in Blocks |-> IF b >= 5 THEN b - 3 ELSE b]
RECURSIVE Anc(_)
Anc(b) == IF b = 0 THEN {0} ELSE {b} \cup Anc(Parent[b])
Max(a, b) == IF a > b THEN a ELSE b

VARIABLES
  mode,   \* "down", "on" with the store, "off" without
  db,     \* what transactions see: the tip, the block of the coins in the
          \* database, the block noted for them, the height up to which blocks
          \* are pruned
  disk,   \* the same after a crash
  bur,    \* the block of the store on disk, None if there is no store
  st,     \* the block of the store in memory
  pend,   \* the block that the store is about to write
  synced, \* whether the database was flushed for pend
  hand,   \* whether a handoff has to end first
  target, \* the block to hand over to
  pc,     \* what the chain is in the middle of
  bad     \* whether coins of another block than claimed were used

vars == <<mode, db, disk, bur, st, pend, synced, hand, target, pc, bad>>
store == <<bur, st, pend, synced>>

Init ==
  /\ mode = "down"
  /\ db \in {[tip |-> 0, lev |-> 0, key |-> 0, low |-> 0],
             \* A database from before there was a note.
             [tip |-> 2, lev |-> 2, key |-> None, low |-> 0]}
  /\ disk = db
  /\ bur = None /\ st = None /\ pend = None /\ synced = FALSE
  /\ hand = FALSE /\ target = None /\ pc = "idle" /\ bad = FALSE

\* Whether the blocks after b are there up to the tip.
CanReplay(d, b) == b \in Anc(d.tip) /\ Height[b] >= d.low

DbFlush == disk' = db /\ UNCHANGED <<mode, db, store, hand, target, pc, bad>>

Crash ==
  /\ mode # "down"
  /\ mode' = "down" /\ db' = disk /\ st' = None /\ pend' = None
  /\ synced' = FALSE /\ hand' = FALSE /\ target' = None /\ pc' = "idle"
  /\ UNCHANGED <<disk, bur, bad>>

Claim == IF db.key = None THEN db.tip ELSE db.key

----------------------------------------------------------------------------
\* The start. Connecting the missing blocks again is one step, since they are
\* only in memory until the store writes them.

StartOn(resume) ==
  LET d == IF WriteKey THEN [db EXCEPT !.key = Claim] ELSE db IN
  /\ mode = "down" /\ mode' = "on" /\ db' = d
  /\ UNCHANGED <<pend, synced, target, pc>>
  /\ IF bur # None /\ CanReplay(d, bur)
     THEN st' = d.tip /\ UNCHANGED <<disk, bur, hand, bad>>
     ELSE IF bur # None /\ resume /\ d.tip = 0
     THEN hand' = TRUE /\ st' = bur /\ UNCHANGED <<disk, bur, bad>>
     ELSE IF CanReplay(d, Claim)
     THEN \* Convert the coins in the database.
          /\ disk' = d /\ bur' = Claim /\ st' = d.tip
          /\ bad' = (bad \/ d.lev # Claim)
          /\ UNCHANGED hand
     ELSE \* --rebuildutxoset
          /\ d.low = 0
          /\ bur' = 0 /\ st' = d.tip /\ UNCHANGED <<disk, hand, bad>>

StartOff ==
  /\ mode = "down" /\ mode' = "off"
  /\ UNCHANGED <<disk, store, hand, target, pc>>
  /\ IF CanReplay(db, Claim) \/ (~Branch /\ Height[Claim] >= db.low)
     THEN /\ bad' = (bad \/ db.lev # Claim \/ Claim \notin Anc(db.tip))
          /\ db' = [db EXCEPT !.key = Claim]
     ELSE /\ db.low = 0
          /\ db' = [db EXCEPT !.key = 0, !.lev = 0] /\ UNCHANGED bad

----------------------------------------------------------------------------
\* The chain without the store, as it always was.

Prunes(c) == {db.low, Max(db.low, Height[c] - Keep)}

ConnectOff(c) ==
  /\ mode = "off" /\ Parent[c] = db.tip
  /\ \E low \in Prunes(c) :
       db' = IF Height[db.lev] < low
             THEN [tip |-> c, lev |-> c, key |-> c, low |-> low]
             ELSE [db EXCEPT !.tip = c, !.low = low]
  /\ UNCHANGED <<mode, disk, store, hand, target, pc, bad>>

DisconnectOff ==
  /\ mode = "off" /\ db.tip # 0 /\ Height[db.tip] > db.low
  /\ LET p == Parent[db.tip] IN
     db' = [db EXCEPT !.tip = p, !.lev = p, !.key = p]
  /\ UNCHANGED <<mode, disk, store, hand, target, pc, bad>>

FlushCoinsOff ==
  /\ mode = "off"
  /\ db' = [db EXCEPT !.lev = db.tip, !.key = db.tip]
  /\ UNCHANGED <<mode, disk, store, hand, target, pc, bad>>

----------------------------------------------------------------------------
\* The chain with the store.

Idle == mode = "on" /\ pc = "idle" /\ ~hand

CommitConnect(c) ==
  \E low \in Prunes(c) : db' = [db EXCEPT !.tip = c, !.low = low]

Connect(c) ==
  /\ Idle /\ Parent[c] = db.tip /\ Height[st] - Height[bur] < MaxMem
  /\ target' = c /\ pc' = "connect"
  /\ IF ConnectLate THEN CommitConnect(c) /\ UNCHANGED st
                    ELSE st' = c /\ UNCHANGED db
  /\ UNCHANGED <<mode, disk, bur, pend, synced, hand, bad>>

Connected ==
  /\ mode = "on" /\ pc = "connect" /\ pc' = "idle" /\ target' = None
  /\ IF ConnectLate THEN st' = target /\ UNCHANGED db
                    ELSE CommitConnect(target) /\ UNCHANGED st
  /\ UNCHANGED <<mode, disk, bur, pend, synced, hand, bad>>

\* Takes the newest block out of the store, also from its disk if it is there.
\* A block that is being written has to get there first.
Undo ==
  /\ st # pend
  /\ st' = Parent[st] /\ bur' = IF st = bur THEN Parent[st] ELSE bur

Disconnect ==
  /\ Idle /\ db.tip # 0 /\ Height[db.tip] > db.low
  /\ pc' = "disconnect" /\ target' = Parent[db.tip]
  /\ IF UndoFirst THEN Undo /\ UNCHANGED db
                  ELSE db' = [db EXCEPT !.tip = Parent[db.tip]]
                       /\ UNCHANGED <<st, bur>>
  /\ UNCHANGED <<mode, disk, pend, synced, hand, bad>>

Disconnected ==
  /\ mode = "on" /\ pc = "disconnect" /\ pc' = "idle" /\ target' = None
  /\ IF UndoFirst THEN db' = [db EXCEPT !.tip = target]
                       /\ UNCHANGED <<st, bur>>
                  ELSE Undo /\ UNCHANGED db
  /\ UNCHANGED <<mode, disk, pend, synced, hand, bad>>

\* Another goroutine moves the oldest blocks to disk, whatever the chain does.
Bury(b) ==
  /\ mode = "on" /\ ~hand /\ pend = None /\ b \in Anc(st) \ Anc(bur)
  /\ pend' = b /\ synced' = ~FlushFirst
  /\ UNCHANGED <<mode, db, disk, bur, st, hand, target, pc, bad>>

BuryFlush ==
  /\ pend # None /\ ~synced /\ synced' = TRUE /\ disk' = db
  /\ UNCHANGED <<mode, db, bur, st, pend, hand, target, pc, bad>>

Buried ==
  /\ pend # None /\ synced /\ bur' = pend /\ pend' = None /\ synced' = FALSE
  /\ UNCHANGED <<mode, db, disk, st, hand, target, pc, bad>>

----------------------------------------------------------------------------
\* The fast sync replaces the store of the genesis block, and then moves the
\* chain. The coins in the database stay those of the genesis block. It only
\* runs right after a start, in a database that nothing was synced to.

Load(t) ==
  /\ mode = "on" /\ pc = "idle" /\ db.tip = 0 /\ pend = None /\ t # 0
  /\ disk.tip = 0 /\ db.key = 0
  /\ target' = t /\ hand' = TRUE
  /\ IF hand /\ (bur = t \/ ~Match)
     THEN pc' = "loaded" /\ UNCHANGED <<bur, st>>
     ELSE pc' = "load" /\ bur' = None /\ st' = None
  /\ UNCHANGED <<mode, db, disk, pend, synced, bad>>

Loaded ==
  /\ mode = "on" /\ pc = "load" /\ pc' = "loaded"
  /\ bur' = target /\ st' = target
  /\ UNCHANGED <<mode, db, disk, pend, synced, hand, target, bad>>

Commit ==
  /\ mode = "on" /\ pc = "loaded" /\ pc' = "idle"
  /\ db' = [db EXCEPT !.tip = target]
  /\ hand' = FALSE /\ target' = None
  /\ UNCHANGED <<mode, disk, store, bad>>

Next ==
  \/ DbFlush \/ Crash \/ StartOff \/ \E r \in BOOLEAN : StartOn(r)
  \/ \E c \in Blocks \ {0} : ConnectOff(c) \/ Connect(c) \/ Load(c)
  \/ DisconnectOff \/ FlushCoinsOff
  \/ Connected \/ Disconnect \/ Disconnected
  \/ \E b \in Blocks : Bury(b)
  \/ BuryFlush \/ Buried \/ Loaded \/ Commit

Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
\* Validation only sees the coins after the tip.
Right == ~bad /\ (Idle => st = db.tip)

\* After a crash, the store can go on from its block, since that is part of the
\* chain and no block after it is pruned. Only after a handoff may
\* the database have nothing of the chain yet. The store is made again then, or
\* kept for the next handoff.
Usable ==
  (mode = "on" /\ bur # None) =>
    \/ CanReplay(disk, bur)
    \/ disk.tip = 0 /\ CanReplay(disk, disk.key)

=============================================================================
