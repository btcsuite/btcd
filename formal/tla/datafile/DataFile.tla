----------------------------- MODULE DataFile ------------------------------
(* The values that database/ffldb keeps in flat files, and what is left of   *)
(* them after a crash.                                                       *)
(*                                                                           *)
(* A commit appends values to the files and puts their locations and the end *)
(* of the files into the metadata. The metadata is cached, and reaches the   *)
(* disk in one atomic batch. Each value in the files gets to the disk on its *)
(* own at any time, and for certain when its file is synced.                 *)
EXTENDS Integers

CONSTANTS
  Files,         \* the number of files, with two places each
  MaxCrashes,
  MaxWrites,

  \* The rules. Each canary switches one off.
  SyncFirst,     \* sync the current file before the metadata is written
  SyncOnRoll,    \* sync a file before the next one is started
  EndWithRows,   \* the end is in the same batch as the locations
  Cut,           \* at a start, cut off what comes after the end
  Undo,          \* cut off what a failed commit has written
  LookAtRows,    \* prune no file that a location leads to
  FlushFirst     \* write the metadata before pruned files are deleted

Keys == 1..2
Places == 1..2*Files
FileOf(p) == (p + 1) \div 2
None == 0

VARIABLES
  data, disk,       \* the value at each place, in the page cache and on disk
  rows, rowsDisk,   \* the location and the value of each key
  end, endDisk,     \* the first free place according to the metadata
  size,             \* the next place that is written
  next,             \* the next value, so that all values are different
  doomed,           \* the files before this one are being deleted
  up, crashes

vars == <<data, disk, rows, rowsDisk, end, endDisk, size, next, doomed, up,
          crashes>>

NoRow == [at |-> 0, v |-> None]

Init ==
  /\ data = [p \in Places |-> None] /\ disk = data
  /\ rows = [k \in Keys |-> NoRow] /\ rowsDisk = rows
  /\ end = 1 /\ endDisk = 1 /\ size = 1 /\ next = 1
  /\ doomed = 1 /\ up = TRUE /\ crashes = 0

Synced(f) == [p \in Places |-> IF FileOf(p) = f THEN data[p] ELSE disk[p]]

\* A commit with one value. The first place of a file closes the file before.
Append ==
  /\ data' = [data EXCEPT ![size] = next] /\ next' = next + 1
  /\ disk' = IF SyncOnRoll /\ size > 1 /\ FileOf(size) # FileOf(size - 1)
             THEN Synced(FileOf(size - 1)) ELSE disk

Put(k) ==
  /\ up /\ doomed = 1 /\ size \in Places /\ next <= MaxWrites /\ Append
  /\ rows' = [rows EXCEPT ![k] = [at |-> size, v |-> next]]
  /\ size' = size + 1 /\ end' = size + 1
  /\ UNCHANGED <<rowsDisk, endDisk, doomed, up, crashes>>

\* A commit that fails after its write to the file, for example on a full disk.
Fail ==
  /\ up /\ doomed = 1 /\ size \in Places
  /\ next <= MaxWrites /\ next' = next + 1
  /\ IF Undo
     THEN /\ UNCHANGED <<data, size>>
          /\ disk' = IF FileOf(size) # FileOf(size - 1) THEN
                        Synced(FileOf(size - 1)) ELSE disk
     ELSE /\ data' = [data EXCEPT ![size] = next] /\ size' = size + 1
          /\ UNCHANGED disk
  /\ UNCHANGED <<rows, rowsDisk, end, endDisk, doomed, up, crashes>>

Delete(k) ==
  /\ up /\ doomed = 1 /\ rows[k] # NoRow
  /\ rows' = [rows EXCEPT ![k] = NoRow]
  /\ UNCHANGED <<data, disk, rowsDisk, end, endDisk, size, next, doomed, up,
                 crashes>>

\* The operating system writes something early.
Evict ==
  /\ up
  /\ \E p \in Places : disk' = [disk EXCEPT ![p] = data[p]]
  /\ UNCHANGED <<data, rows, rowsDisk, end, endDisk, size, next, doomed, up,
                 crashes>>

\* Metadata goes to the disk. Without EndWithRows, the end stays behind.
Flushed ==
  /\ disk' = IF SyncFirst /\ size > 1 THEN Synced(FileOf(size - 1)) ELSE disk
  /\ rowsDisk' = rows
  /\ endDisk' = IF EndWithRows THEN end ELSE endDisk

Flush ==
  /\ up /\ doomed = 1 /\ Flushed
  /\ UNCHANGED <<data, rows, end, size, next, doomed, up, crashes>>

FlushEnd ==
  /\ ~EndWithRows /\ up /\ endDisk' = end
  /\ UNCHANGED <<data, disk, rows, rowsDisk, end, size, next, doomed, up,
                 crashes>>

\* A commit that prunes: nothing leads to the files before f any more, and f isn't
\* after the current file.
Prune(f) ==
  /\ up /\ doomed = 1 /\ size > 1 /\ f \in 2..FileOf(size - 1)
  /\ LookAtRows => \A k \in Keys : rows[k] # NoRow => FileOf(rows[k].at) >= f
  /\ \E p \in Places : FileOf(p) < f /\ data[p] # None
  /\ IF FlushFirst THEN Flushed ELSE UNCHANGED <<disk, rowsDisk, endDisk>>
  /\ doomed' = f
  /\ UNCHANGED <<data, rows, end, size, next, up, crashes>>

\* The files go one by one, from the first, and at once from the disk.
Remove ==
  /\ up /\ doomed > 1
  /\ \/ \E p \in Places :
          /\ FileOf(p) < doomed /\ data[p] # None
          /\ \A q \in Places : FileOf(q) < FileOf(p) => data[q] = None
          /\ data' = [q \in Places |->
                        IF FileOf(q) = FileOf(p) THEN None ELSE data[q]]
          /\ disk' = [q \in Places |->
                        IF FileOf(q) = FileOf(p) THEN None ELSE disk[q]]
          /\ UNCHANGED doomed
     \/ /\ \A p \in Places : FileOf(p) < doomed => data[p] = None
        /\ doomed' = 1 /\ UNCHANGED <<data, disk>>
  /\ UNCHANGED <<rows, rowsDisk, end, endDisk, size, next, up, crashes>>

Crash ==
  /\ up /\ crashes < MaxCrashes /\ crashes' = crashes + 1 /\ up' = FALSE
  /\ data' = disk /\ rows' = rowsDisk /\ end' = endDisk
  /\ size' = 1 /\ doomed' = 1
  /\ UNCHANGED <<disk, rowsDisk, endDisk, next>>

\* reconcileStore. A cut gets to the disk like a write, by a sync or later.
Open ==
  /\ ~up /\ up' = TRUE /\ size' = end
  /\ data' = IF Cut THEN [p \in Places |-> IF p < end THEN data[p] ELSE None]
             ELSE data
  /\ UNCHANGED <<disk, rows, rowsDisk, end, endDisk, next, doomed, crashes>>

Next ==
  \/ \E k \in Keys : Put(k) \/ Delete(k)
  \/ \E f \in 2..Files : Prune(f)
  \/ Fail \/ Evict \/ Flush \/ FlushEnd \/ Remove \/ Crash \/ Open

Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
\* Each location leads to its value.
Right == up => \A k \in Keys : rows[k] # NoRow => data[rows[k].at] = rows[k].v

\* The files end where the metadata says so. A database whose files are shorter
\* isn't opened, and values after the end would never be deleted.
Ends == up =>
  /\ end > 1 => data[end - 1] # None
  /\ \A p \in Places : p >= end => data[p] = None
=============================================================================
