---------------------------- MODULE FilterStore ----------------------------
(* What blockchain/filterstore leaves on disk after a crash.                 *)
(*                                                                           *)
(* The data file is a sequence of places. A filter is modeled by the block   *)
(* that it belongs to. Each place, each record and the mark reach the disk   *)
(* on their own at any time after they were written, and for certain with a  *)
(* sync of their file. The two steps of a sync in between are visible, since *)
(* other goroutines go on writing.                                           *)
EXTENDS Integers

CONSTANTS
  Places,      \* the number of places in the data file
  MaxCrashes,

  \* The rules. Each canary switches one off.
  DataFirst,   \* sync the data before the mark is moved
  RecordFirst, \* sync the records before the mark is moved
  Check,       \* at a start, read the filters after the mark
  Clear,       \* clear the records whose filters are wrong
  ClearFirst,  \* sync the cleared records before anything else is written
  AboveMark,   \* never write below the mark
  WaitWrites   \* the mark only covers filters that are written completely

Heights == 1..2
Blocks == 1..3         \* block 3 takes the place of block 2 in a reorganization
HeightOf(b) == IF b = 1 THEN 1 ELSE 2
None == 0
Free == Places + 1

VARIABLES
  data, dataDisk,  \* the filter in each place, None if nothing was written
  rec, recDisk,    \* the block and the place of the record at each height
  mark, markDisk,  \* the places before it are durable
  size,            \* the next place, in memory
  busy,            \* a filter that has its place, but isn't written yet
  sync,            \* the step of a sync, and the size that it is for
  up, crashes,
  safe             \* what a completed Sync has promised, by height

vars == <<data, dataDisk, rec, recDisk, mark, markDisk, size, busy, sync, up,
          crashes, safe>>

NoRec == [b |-> None, at |-> Free]
Idle == [pc |-> "idle", to |-> 1]
NotBusy == [b |-> None, at |-> Free]

Init ==
  /\ data = [p \in 1..Places |-> None] /\ dataDisk = data
  /\ rec = [h \in Heights |-> NoRec] /\ recDisk = rec
  /\ mark = 1 /\ markDisk = 1 /\ size = 1
  /\ busy = NotBusy /\ sync = Idle /\ up = TRUE /\ crashes = 0
  /\ safe = [h \in Heights |-> NoRec]

\* Store.write in three steps: take a place, write the filter, write the record.
\* Two goroutines may do this at once, one of which is left between the steps.
Take(b) ==
  /\ up /\ busy = NotBusy /\ size <= Places
  /\ busy' = [b |-> b, at |-> size] /\ size' = size + 1
  /\ UNCHANGED <<data, dataDisk, rec, recDisk, mark, markDisk, sync, up,
                 crashes, safe>>

Write ==
  /\ up /\ busy # NotBusy
  /\ data' = [data EXCEPT ![busy.at] = busy.b]
  /\ rec' = [rec EXCEPT ![HeightOf(busy.b)] = busy]
  /\ safe' = [safe EXCEPT ![HeightOf(busy.b)] = NoRec]
  /\ busy' = NotBusy
  /\ UNCHANGED <<dataDisk, recDisk, mark, markDisk, size, sync, up, crashes>>

\* Parts of the files reach the disk early.
Evict ==
  /\ up
  /\ \/ \E p \in 1..Places : dataDisk' = [dataDisk EXCEPT ![p] = data[p]]
        /\ UNCHANGED <<recDisk, markDisk>>
     \/ \E h \in Heights : recDisk' = [recDisk EXCEPT ![h] = rec[h]]
        /\ UNCHANGED <<dataDisk, markDisk>>
     \/ markDisk' = mark /\ UNCHANGED <<dataDisk, recDisk>>
  /\ UNCHANGED <<data, rec, mark, size, busy, sync, up, crashes, safe>>

SyncStart ==
  /\ up /\ sync.pc = "idle" /\ (WaitWrites => busy = NotBusy)
  /\ sync' = [pc |-> "data", to |-> size]
  /\ UNCHANGED <<data, dataDisk, rec, recDisk, mark, markDisk, size, busy, up,
                 crashes, safe>>

SyncData ==
  /\ up /\ sync.pc = "data" /\ sync' = [sync EXCEPT !.pc = "index"]
  /\ dataDisk' = IF DataFirst THEN data ELSE dataDisk
  /\ UNCHANGED <<data, rec, recDisk, mark, markDisk, size, busy, up, crashes,
                 safe>>

SyncIndex ==
  /\ up /\ sync.pc = "index" /\ sync' = [sync EXCEPT !.pc = "mark"]
  /\ recDisk' = IF RecordFirst THEN rec ELSE recDisk
  /\ markDisk' = IF RecordFirst THEN mark ELSE markDisk
  /\ UNCHANGED <<data, dataDisk, rec, mark, size, busy, up, crashes, safe>>

SyncMark ==
  /\ up /\ sync.pc = "mark" /\ mark' = sync.to /\ sync' = Idle
  /\ safe' = [h \in Heights |->
       IF rec[h] # NoRec /\ rec[h].at < sync.to THEN rec[h] ELSE safe[h]]
  /\ UNCHANGED <<data, dataDisk, rec, recDisk, markDisk, size, busy, up,
                 crashes>>

Crash ==
  /\ up /\ crashes < MaxCrashes /\ crashes' = crashes + 1 /\ up' = FALSE
  /\ data' = dataDisk /\ rec' = recDisk /\ mark' = markDisk
  /\ busy' = NotBusy /\ sync' = Idle /\ size' = 1
  /\ UNCHANGED <<dataDisk, recDisk, markDisk, safe>>

\* openFiles. The length of the file is that of the filters that got to the disk.
\* It can be shorter than the mark if somebody has cut it.
Good(r) == data[r.at] = r.b
Length == IF \A p \in 1..Places : data[p] = None THEN 1
          ELSE 1 + (CHOOSE p \in 1..Places :
                      data[p] # None /\ \A q \in p+1..Places : data[q] = None)

Trusted(r) ==
  \/ r = NoRec
  \/ r.at < mark /\ r.at < Length
  \/ ~Check
  \/ Good(r)

Open ==
  /\ ~up /\ up' = TRUE
  /\ size' = IF AboveMark /\ mark > Length THEN mark ELSE Length
  /\ rec' = IF Clear THEN [h \in Heights |->
                IF Trusted(rec[h]) THEN rec[h] ELSE NoRec]
            ELSE rec
  /\ recDisk' = IF ClearFirst THEN rec' ELSE recDisk
  /\ UNCHANGED <<data, dataDisk, mark, markDisk, busy, sync, crashes, safe>>

\* Somebody deletes the data file while the store is closed.
Cut ==
  /\ ~up /\ data' = [p \in 1..Places |-> None] /\ dataDisk' = data'
  /\ data # data' /\ safe' = [h \in Heights |-> NoRec]
  /\ UNCHANGED <<rec, recDisk, mark, markDisk, size, busy, sync, up, crashes>>

Next ==
  \/ \E b \in Blocks : Take(b)
  \/ Write \/ Evict \/ SyncStart \/ SyncData \/ SyncIndex \/ SyncMark
  \/ Crash \/ Open \/ Cut

Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
\* A record that the store uses leads to the filter of its block. The checksum
\* would find out during a lookup, but the filter would not be built again.
Right == up /\ Clear => \A h \in Heights : rec[h] # NoRec => Good(rec[h])

\* Without Clear, the store would have to remember which records are wrong. This is
\* what would happen if it did so until the next start only.
RightAfterMark ==
  up => \A h \in Heights :
    rec[h] # NoRec /\ rec[h].at < mark => Good(rec[h])

\* What a Sync has promised is there, unless something took its place.
Kept == up => \A h \in Heights : safe[h] # NoRec => rec[h] = safe[h]
=============================================================================
