----------------------------- MODULE IndexStore -----------------------------
(***************************************************************************)
(* The commits, merges and recovery of blockchain/indexstore.              *)
(*                                                                         *)
(* A node adds and removes blocks. The newest ones are in memory only. A   *)
(* burial writes the oldest of them as a run, a merge replaces neighbors   *)
(* by one run, and a cut removes blocks that are on disk by lowering the   *)
(* number of blocks of a run that count. They run at the same time, but    *)
(* take turns to commit.                                                   *)
(*                                                                         *)
(* A crash may come between any two steps. It loses what wasn't synced, of *)
(* the names in the directory any choice of those that weren't, and takes  *)
(* the node back to the chain that its database has saved. That happens    *)
(* independently, so the index may be ahead of the chain or behind it, or  *)
(* have the blocks of another branch.                                      *)
(*                                                                         *)
(* A run is the sequence of its blocks. What is in a run about a block is  *)
(* left to the proofs in formal/lean/indexstore and to the tests.          *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    MaxBlocks,    \* the number of blocks that are ever made
    MaxHeight,    \* the longest chain
    MaxFiles,     \* the number of files that are ever written
    MaxCrashes,

    \* Each of these switches off one rule of the design if it is FALSE.
    SyncRun, SyncNames, CarryCut, KeepUsed, DeleteLate, WaitForBurial,
    Compare, Neighbors

VARIABLES
    chain,    \* the node's blocks; no two have the same number
    saved,    \* the chain that a crash leaves
    made,     \* the number of blocks made
    inMem,    \* the blocks in memory
    base,     \* the runs in use: a sequence of [file, use]
    disk,     \* file -> [blocks, synced]
    names,    \* files whose names have been synced
    man, old, \* the manifest that is seen, and the one that is durable
    next,     \* the next file
    lock,     \* who commits
    bury, cut, merge,  \* the three tasks
    snap,     \* a reader
    crashes

vars == <<chain, saved, made, inMem, base, disk, names, man, old, next, lock, bury,
          cut, merge, snap, crashes>>

None == [pc |-> "idle"]

Prefix(s, n) == SubSeq(s, 1, n)

(* What the runs of a base say: the blocks of each one that count.         *)
RECURSIVE Stored(_)
Stored(b) == IF b = <<>> THEN <<>>
             ELSE Prefix(disk[Head(b).file].blocks, Head(b).use) \o Stored(Tail(b))

RECURSIVE Length(_)
Length(b) == IF b = <<>> THEN 0 ELSE Head(b).use + Length(Tail(b))

Files(b) == {b[i].file : i \in DOMAIN b}

(* A base without its blocks from a height on.                             *)
RECURSIVE Cut(_, _)
Cut(b, n) ==
    IF b = <<>> \/ n = 0 THEN <<>>
    ELSE IF Head(b).use >= n THEN <<[Head(b) EXCEPT !.use = n]>>
    ELSE <<Head(b)>> \o Cut(Tail(b), n - Head(b).use)

Init ==
    /\ chain = <<>> /\ saved = <<>> /\ made = 0 /\ inMem = <<>>
    /\ base = <<>> /\ disk = <<>> /\ names = {}
    /\ man = <<>> /\ old = <<>>
    /\ next = 1 /\ lock = "none"
    /\ bury = None /\ cut = None /\ merge = None /\ snap = None
    /\ crashes = 0

-----------------------------------------------------------------------------
(* The node. Truncate drops what is in memory first. Then it commits a cut *)
(* if that wasn't enough, and nothing else happens to the chain meanwhile. *)

Connect ==
    /\ made < MaxBlocks /\ Len(chain) < MaxHeight /\ cut.pc = "idle"
    /\ made' = made + 1
    /\ chain' = Append(chain, made')
    /\ inMem' = Append(inMem, made')
    /\ UNCHANGED <<saved, base, disk, names, man, old, next, lock, bury, cut, merge,
                   snap, crashes>>

Save ==
    /\ saved # chain /\ saved' = chain
    /\ UNCHANGED <<chain, made, inMem, base, disk, names, man, old, next, lock,
                   bury, cut, merge, snap, crashes>>

Burying == IF bury.pc = "idle" \/ ~WaitForBurial THEN 0 ELSE bury.n

Truncate ==
    /\ cut.pc = "idle"
    /\ \E n \in 0..Len(chain) - 1 :
        /\ n >= Length(base) + Burying \/ Burying = 0
        /\ chain' = Prefix(chain, n)
        /\ inMem' = Prefix(inMem, IF n > Length(base) THEN n - Length(base)
                                  ELSE 0)
        /\ cut' = IF n < Length(base) THEN [pc |-> "ready", n |-> n]
                  ELSE None
    /\ UNCHANGED <<saved, made, base, disk, names, man, old, next, lock, bury, merge,
                   snap, crashes>>

-----------------------------------------------------------------------------
(* Files *)

Write(blocks) ==
    /\ next <= MaxFiles
    /\ disk' = [f \in DOMAIN disk \cup {next} |->
        IF f = next THEN [blocks |-> blocks, synced |-> SyncRun] ELSE disk[f]]
    /\ next' = next + 1

StartBury ==
    /\ bury.pc = "idle" /\ cut.pc = "idle"
    /\ \E n \in 1..Len(inMem) :
        /\ Write(Prefix(inMem, n))
        /\ bury' = [pc |-> "ready", n |-> n, file |-> next]
    /\ UNCHANGED <<chain, saved, made, inMem, base, names, man, old, lock, cut, merge,
                   snap, crashes>>

(* A merge takes runs that follow each other, as they are when it starts.  *)
StartMerge ==
    /\ merge.pc = "idle"
    /\ \E i, j \in DOMAIN base :
        /\ i < j
        /\ LET in == IF Neighbors THEN SubSeq(base, i, j)
                     ELSE <<base[i], base[j]>>
           IN /\ Write(Stored(in))
              /\ merge' = [pc |-> "ready", in |-> Files(in), file |-> next,
                           use |-> Length(in)]
    /\ UNCHANGED <<chain, saved, made, inMem, base, names, man, old, lock, bury, cut,
                   snap, crashes>>

(* The base that a commit leads to. A cut since the merge began has left a *)
(* beginning of its inputs. The new run is cut at the same place.          *)
Left(t) == SelectSeq(base, LAMBDA r : r.file \in t.in)
First(t) == CHOOSE i \in DOMAIN base :
    base[i].file \in t.in /\ \A k \in 1..i-1 : base[k].file \notin t.in

Merged(t) ==
    IF Left(t) = <<>> THEN base
    ELSE Prefix(base, First(t) - 1)
         \o <<[file |-> t.file,
               use |-> IF CarryCut THEN Length(Left(t)) ELSE t.use]>>
         \o SelectSeq(SubSeq(base, First(t), Len(base)),
                      LAMBDA r : r.file \notin t.in)

Tasks == {"bury", "cut", "merge"}
Task(k) == IF k = "bury" THEN bury ELSE IF k = "cut" THEN cut ELSE merge
Set(k, t) ==
    /\ bury' = IF k = "bury" THEN t ELSE bury
    /\ cut' = IF k = "cut" THEN t ELSE cut
    /\ merge' = IF k = "merge" THEN t ELSE merge

Target(k) ==
    IF k = "bury" THEN Append(base, [file |-> bury.file, use |-> bury.n])
    ELSE IF k = "cut" THEN Cut(base, cut.n) ELSE Merged(merge)

(* The commit: the names of the new files, the manifest, and its name.     *)
NameSync(k) ==
    /\ lock = "none" /\ Task(k).pc = "ready"
    /\ lock' = k
    /\ names' = IF SyncNames THEN DOMAIN disk ELSE names
    /\ Set(k, [pc |-> "named", base |-> Target(k),
               n |-> IF k = "bury" THEN bury.n ELSE 0])
    /\ UNCHANGED <<chain, saved, made, inMem, base, disk, man, old, next, snap,
                   crashes>>

Rename(k) ==
    /\ lock = k /\ Task(k).pc = "named"
    /\ man' = Task(k).base
    /\ Set(k, [Task(k) EXCEPT !.pc = "renamed"])
    /\ UNCHANGED <<chain, saved, made, inMem, base, disk, names, old, next, lock,
                   snap, crashes>>

(* Once its name is durable, readers get the new base, and buried blocks   *)
(* leave memory at the same moment.                                        *)
Install(k) ==
    /\ lock = k /\ Task(k).pc = "renamed"
    /\ old' = man
    /\ names' = names \cup Files(man)
    /\ base' = Task(k).base
    /\ inMem' = IF k = "bury"
                THEN SubSeq(inMem, Task(k).n + 1, Len(inMem)) ELSE inMem
    /\ lock' = "none"
    /\ Set(k, None)
    /\ UNCHANGED <<chain, saved, made, disk, man, next, snap, crashes>>

(* Files are deleted once neither a manifest nor a reader needs them.      *)
InProgress ==
    UNION {CASE Task(k).pc = "idle" -> {}
             [] Task(k).pc = "ready" ->
                IF k = "cut" THEN {} ELSE {Task(k).file}
             [] OTHER -> Files(Task(k).base) : k \in Tasks}

Delete ==
    /\ \E f \in DOMAIN disk :
        /\ f \notin Files(base) \cup InProgress
        /\ DeleteLate => f \notin Files(old)
        /\ KeepUsed /\ snap.pc = "open" => f \notin Files(snap.base)
        /\ disk' = [i \in DOMAIN disk \ {f} |-> disk[i]]
    /\ UNCHANGED <<chain, saved, made, inMem, base, names, man, old, next, lock, bury,
                   cut, merge, snap, crashes>>

(* A version that deletes the inputs of a merge when the manifest that     *)
(* replaces them has been renamed, but is not durable yet.                 *)
DeleteEarly ==
    /\ ~DeleteLate /\ lock = "merge" /\ merge.pc = "renamed"
    /\ \E f \in Files(base) \ Files(man) :
        /\ snap.pc = "open" => f \notin Files(snap.base)
        /\ names' = names \ {f}
    /\ UNCHANGED <<chain, saved, made, inMem, base, disk, man, old, next, lock, bury,
                   cut, merge, snap, crashes>>

-----------------------------------------------------------------------------
(* A reader, which keeps what it saw at first. *)

Open ==
    /\ snap.pc = "idle" /\ cut.pc = "idle"
    /\ snap' = [pc |-> "open", base |-> base, mem |-> inMem, want |-> chain]
    /\ UNCHANGED <<chain, saved, made, inMem, base, disk, names, man, old, next, lock,
                   bury, cut, merge, crashes>>

Release ==
    /\ snap.pc = "open" /\ snap' = None
    /\ UNCHANGED <<chain, saved, made, inMem, base, disk, names, man, old, next, lock,
                   bury, cut, merge, crashes>>

-----------------------------------------------------------------------------
(* A crash keeps one of the two manifests, and the files whose names were  *)
(* synced with any of the others. The node compares the blocks of the two  *)
(* from the newest one down, cuts off those that its chain doesn't have,   *)
(* and connects those that the index lacks. The cut is a commit too, which *)
(* another crash may undo; that leads to the same state as the first.      *)
Same(s, c) ==
    IF \E n \in 0..Len(s) : n <= Len(c) /\ (n = 0 \/ s[n] = c[n])
    THEN CHOOSE n \in 0..Len(s) :
        /\ n <= Len(c) /\ (n = 0 \/ s[n] = c[n])
        /\ \A k \in n+1..Len(s) : k > Len(c) \/ s[k] # c[k]
    ELSE 0

Crash ==
    /\ crashes < MaxCrashes
    /\ \E m \in {man, old}, lost \in SUBSET (DOMAIN disk \ names) :
        LET left == saved
            n == Len(left)
            have == Stored(m)
            keep == IF Compare THEN Same(have, left)
                    ELSE IF Len(have) < n THEN Len(have) ELSE n
            b == Cut(m, keep)
        IN /\ Files(m) \subseteq DOMAIN disk
           /\ disk' = [f \in (DOMAIN disk \ lost) \cap Files(m) |-> disk[f]]
           /\ chain' = left
           /\ base' = b /\ man' = b /\ old' = m
           /\ names' = Files(m)
           /\ inMem' = SubSeq(left, keep + 1, n)
    /\ lock' = "none"
    /\ bury' = None /\ cut' = None /\ merge' = None /\ snap' = None
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<saved, made, next>>

Next ==
    \/ Connect \/ Save \/ Truncate \/ StartBury \/ StartMerge
    \/ \E k \in Tasks : NameSync(k) \/ Rename(k) \/ Install(k)
    \/ Delete \/ DeleteEarly \/ Open \/ Release \/ Crash

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Whatever a crash leaves can be opened: all files that a manifest names  *)
(* are there, with their content.                                          *)
Recoverable ==
    \A m \in {man, old} : \A f \in Files(m) :
        f \in names /\ f \in DOMAIN disk /\ disk[f].synced

(* Lookups see exactly the blocks of the node's chain, in their order.     *)
Current ==
    /\ Files(base) \subseteq DOMAIN disk
    /\ cut.pc = "idle" => Stored(base) \o inMem = chain
    /\ cut.pc # "idle" => inMem = <<>> /\ chain = Prefix(Stored(base), Len(chain))

(* No block counts in two runs.                                            *)
Once == \A i, j \in DOMAIN base : i # j => base[i].file # base[j].file

(* A reader goes on seeing what it saw at first.                           *)
Stable ==
    snap.pc = "open" =>
        /\ Files(snap.base) \subseteq DOMAIN disk
        /\ Stored(snap.base) \o snap.mem = snap.want
=============================================================================
