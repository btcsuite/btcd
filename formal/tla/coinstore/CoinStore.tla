----------------------------- MODULE CoinStore -----------------------------
(***************************************************************************)
(* The commits, merges and recovery of blockchain/coinstore.               *)
(*                                                                         *)
(* A node adds and removes blocks. The newest ones are in memory only. A   *)
(* burial writes the oldest of them, a merge replaces some runs by one,    *)
(* and an undo removes a block that is buried already. They run at the     *)
(* same time, but take turns to commit. A crash may come between any two   *)
(* steps. It loses what wasn't synced, and of the names in the directory   *)
(* any choice of those that weren't.                                       *)
(*                                                                         *)
(* A run is the set of its coins; the index and the order inside a run are *)
(* left to the tests. The position of a coin is the coin itself.           *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    Coins,        \* outpoints
    MaxHeight,    \* the longest chain
    MaxFiles,     \* bounds the number of files that are ever written
    MaxCrashes,

    \* Each of these switches off one rule of the design if it is FALSE.
    SyncRun, SyncSpent, SyncNames, CarryLate, Relocate, KeepUsed, CopyBits,
    DeleteLate, DropWithInstall, UndoFirst

VARIABLES
    chain,    \* the node's blocks, which it has on disk: [sp, cr]
    inMem,    \* how many of the newest are in memory
    base,     \* the store's coins: [h, runs, spent, lists]
    disk,     \* id -> [kind, data, synced], what the running system sees
    names,    \* ids whose names have been synced
    man, old, \* the manifest that is seen, and the one that is durable
    next,     \* the next id
    lock,     \* who commits
    bury, undo, merge,  \* the three tasks
    snap,     \* a reader
    crashes

vars == <<chain, inMem, base, disk, names, man, old, next, lock, bury, undo,
          merge, snap, crashes>>

None == [pc |-> "idle"]

(* The coins after the first h blocks of the chain. *)
RECURSIVE At(_, _)
At(c, h) == IF h = 0 THEN {} ELSE (At(c, h-1) \ c[h].sp) \cup c[h].cr

(* The coins on disk according to a base: what is in a run without a bit.  *)
Live(b, r) == {c \in disk[r].data : <<r, c>> \notin b.spent}
Stored(b) == UNION {Live(b, r) : r \in b.runs}

(* What readers see: the base with the blocks in memory on top.            *)
RECURSIVE Apply(_, _, _)
Apply(set, c, h) ==
    IF h > Len(c) THEN set ELSE Apply((set \ c[h].sp) \cup c[h].cr, c, h+1)

Init ==
    /\ chain = <<>> /\ inMem = 0
    /\ base = [h |-> 0, runs |-> {}, spent |-> {}, lists |-> {}]
    /\ disk = <<>> /\ names = {}
    /\ man = base /\ old = base
    /\ next = 1 /\ lock = "none"
    /\ bury = None /\ undo = None /\ merge = None /\ snap = None
    /\ crashes = 0

-----------------------------------------------------------------------------
(* The node *)

Tip == At(chain, Len(chain))

Connect ==
    /\ Len(chain) < MaxHeight
    /\ undo.pc = "idle"
    /\ \E sp \in SUBSET Tip, cr \in SUBSET Coins :
        /\ cr \cap (Tip \ sp) = {}
        /\ sp \cup cr # {}
        /\ chain' = Append(chain, [sp |-> sp, cr |-> cr])
    /\ inMem' = inMem + 1
    /\ UNCHANGED <<base, disk, names, man, old, next, lock, bury, undo, merge,
                   snap, crashes>>

(* Only a block that isn't being buried can be dropped from memory.        *)
Disconnect ==
    /\ inMem > (IF bury.pc = "idle" THEN 0 ELSE bury.n)
    /\ chain' = SubSeq(chain, 1, Len(chain) - 1)
    /\ inMem' = inMem - 1
    /\ UNCHANGED <<base, disk, names, man, old, next, lock, bury, undo, merge,
                   snap, crashes>>

-----------------------------------------------------------------------------
(* Files *)

Write(id, kind, data, synced) ==
    disk' = [i \in DOMAIN disk \cup {id} |->
        IF i = id THEN [kind |-> kind, data |-> data, synced |-> synced]
        ELSE disk[i]]

(* Where a coin is that is spent, in the base of this moment.              *)
Find(b, c) == CHOOSE r \in b.runs : c \in Live(b, r)

-----------------------------------------------------------------------------
(* A burial writes the coins of n blocks that are left at their end, looks *)
(* up the older ones that they spend, and commits both.                    *)

Blocks(n) == SubSeq(chain, base.h + 1, base.h + n)

RECURSIVE NetSpent(_, _, _)
NetSpent(bs, made, i) ==
    IF i > Len(bs) THEN {}
    ELSE (bs[i].sp \ made) \cup
         NetSpent(bs, (made \cup bs[i].sp) \cup bs[i].cr, i + 1)

StartBury ==
    /\ bury.pc = "idle" /\ undo.pc = "idle" /\ next < MaxFiles
    /\ \E n \in 1..inMem :
        LET bs == Blocks(n)
            made == Apply({}, bs, 1)
            sp == NetSpent(bs, {}, 1)
        IN /\ Write(next, "run", made, SyncRun)
           /\ bury' = [pc |-> "written", n |-> n, file |-> next,
                       locs |-> {<<Find(base, c), c>> : c \in sp},
                       h |-> base.h + n]
    /\ next' = next + 1
    /\ UNCHANGED <<chain, inMem, base, names, man, old, lock, undo, merge,
                   snap, crashes>>

StartUndo ==
    /\ undo.pc = "idle" /\ bury.pc = "idle" /\ inMem = 0 /\ Len(chain) > 0
    /\ next < MaxFiles
    /\ LET b == chain[Len(chain)] IN
        /\ Write(next, "run", b.sp, SyncRun)
        /\ undo' = [pc |-> "written", n |-> 0, file |-> next,
                    locs |-> {<<Find(base, c), c>> : c \in b.cr},
                    h |-> base.h - 1]
        /\ chain' = IF UndoFirst THEN chain
                    ELSE SubSeq(chain, 1, Len(chain) - 1)
    /\ next' = next + 1
    /\ UNCHANGED <<inMem, base, names, man, old, lock, bury, merge, snap,
                   crashes>>

(* A merge takes any runs. It sees the bits as they are when it starts.    *)
StartMerge ==
    /\ merge.pc = "idle" /\ next < MaxFiles
    /\ \E in \in SUBSET base.runs :
        /\ in # {}
        /\ Write(next, "run", UNION {Live(base, r) : r \in in}, SyncRun)
        /\ merge' = [pc |-> "written", in |-> in, file |-> next,
                     before |-> base.spent]
    /\ next' = next + 1
    /\ UNCHANGED <<chain, inMem, base, names, man, old, lock, bury, undo, snap,
                   crashes>>

(* The base that a commit leads to. *)
Moved(l) ==
    IF Relocate /\ (l[1] \notin base.runs \/ l \in base.spent)
    THEN <<Find(base, l[2]), l[2]>> ELSE l

Applied(t) ==
    [h |-> t.h, runs |-> base.runs \cup {t.file},
     spent |-> base.spent \cup {Moved(l) : l \in t.locs}, lists |-> {}]

Late(t) == {l \in base.spent : l[1] \in t.in /\ l \notin t.before}

Merged(t) ==
    [h |-> base.h, runs |-> (base.runs \ t.in) \cup {t.file},
     spent |-> {l \in base.spent : l[1] \notin t.in} \cup
        (IF CarryLate THEN {<<t.file, l[2]>> : l \in Late(t)} ELSE {}),
     lists |-> {}]

(* The commit: a list of what is spent beyond the lists that the manifest  *)
(* has, or one that replaces them; then the names, the manifest, and its   *)
(* name.                                                                   *)
Tasks == {"bury", "undo", "merge"}
Task(k) == IF k = "bury" THEN bury ELSE IF k = "undo" THEN undo ELSE merge
Set(k, t) ==
    /\ bury' = IF k = "bury" THEN t ELSE bury
    /\ undo' = IF k = "undo" THEN t ELSE undo
    /\ merge' = IF k = "merge" THEN t ELSE merge

ListWrite(k) ==
    /\ lock = "none" /\ Task(k).pc = "written" /\ next < MaxFiles + 3
    /\ lock' = k
    /\ LET t == Task(k)
           b == IF k = "merge" THEN Merged(t) ELSE Applied(t)
       IN \E replace \in BOOLEAN :
            /\ Write(next, "list",
                     IF replace THEN b.spent ELSE b.spent \ base.spent,
                     SyncSpent)
            /\ Set(k, [pc |-> "listed", file |-> t.file,
                n |-> IF k = "merge" THEN 0 ELSE t.n, base |->
                [b EXCEPT !.lists =
                    IF replace THEN {next} ELSE base.lists \cup {next}]])
    /\ next' = next + 1
    /\ UNCHANGED <<chain, inMem, base, names, man, old, snap, crashes>>

NameSync(k) ==
    /\ lock = k /\ Task(k).pc = "listed"
    /\ names' = IF SyncNames THEN DOMAIN disk ELSE names
    /\ Set(k, [Task(k) EXCEPT !.pc = "named"])
    /\ UNCHANGED <<chain, inMem, base, disk, man, old, next, lock, snap,
                   crashes>>

(* The new manifest itself is synced before it gets its name.              *)
Rename(k) ==
    /\ lock = k /\ Task(k).pc = "named"
    /\ man' = Task(k).base
    /\ Set(k, [Task(k) EXCEPT !.pc = "renamed"])
    /\ UNCHANGED <<chain, inMem, base, disk, names, old, next, lock, snap,
                   crashes>>

Durable(k) ==
    /\ lock = k /\ Task(k).pc = "renamed"
    /\ old' = man
    /\ names' = DOMAIN disk
    /\ Set(k, [Task(k) EXCEPT !.pc = "durable"])
    /\ UNCHANGED <<chain, inMem, base, disk, man, next, lock, snap, crashes>>

(* From here on, readers get the new base. The buried blocks leave memory  *)
(* at the same moment.                                                     *)
Install(k) ==
    /\ lock = k /\ Task(k).pc = "durable"
    /\ base' = Task(k).base
    /\ inMem' = IF k = "bury" /\ DropWithInstall
                THEN Len(chain) - Task(k).base.h ELSE inMem
    /\ chain' = IF k = "undo" /\ UndoFirst
                THEN SubSeq(chain, 1, Len(chain) - 1) ELSE chain
    /\ snap' = IF snap.pc = "open" /\ ~CopyBits
               THEN [snap EXCEPT !.base.spent = @ \cup base'.spent]
               ELSE snap
    /\ lock' = "none"
    /\ Set(k, None)
    /\ UNCHANGED <<disk, names, man, old, next, crashes>>

(* Files are deleted once neither a manifest nor a reader needs them.      *)
Used(b) == b.runs \cup b.lists
InProgress ==
    (UNION {IF Task(k).pc = "idle" THEN {} ELSE {Task(k).file} : k \in Tasks})
    \cup (UNION {IF Task(k).pc \in {"listed", "named", "renamed", "durable"}
                 THEN Used(Task(k).base) ELSE {} : k \in Tasks})
    \cup (IF merge.pc = "written" THEN merge.in ELSE {})

Delete ==
    /\ \E f \in DOMAIN disk :
        /\ f \notin Used(base)
        /\ f \notin InProgress
        /\ DeleteLate => f \notin Used(old)
        /\ KeepUsed /\ snap.pc = "open" => f \notin snap.base.runs
        /\ disk' = [i \in DOMAIN disk \ {f} |-> disk[i]]
    /\ UNCHANGED <<chain, inMem, base, names, man, old, next, lock, bury,
                   undo, merge, snap, crashes>>

(* A version that deletes the inputs of a merge as soon as it is renamed.  *)
DeleteEarly ==
    /\ ~DeleteLate /\ merge.pc = "named"
    /\ \E f \in base.runs \ merge.base.runs :
        /\ f \in DOMAIN disk
        /\ snap.pc = "open" => f \notin snap.base.runs
        /\ names' = names \ {f}
    /\ UNCHANGED <<chain, inMem, base, disk, man, old, next, lock, bury, undo,
                   merge, snap, crashes>>

-----------------------------------------------------------------------------
(* A reader, which keeps what it saw at first. *)

Open ==
    /\ snap.pc = "idle"
    /\ snap' = [pc |-> "open", base |-> base,
                mem |-> SubSeq(chain, Len(chain) - inMem + 1, Len(chain)),
                want |-> Tip]
    /\ UNCHANGED <<chain, inMem, base, disk, names, man, old, next, lock, bury,
                   undo, merge, crashes>>

Release ==
    /\ snap.pc = "open" /\ snap' = None
    /\ UNCHANGED <<chain, inMem, base, disk, names, man, old, next, lock, bury,
                   undo, merge, crashes>>

-----------------------------------------------------------------------------
(* A crash keeps one of the two manifests, and the files whose names were  *)
(* synced with any of the others. The node opens the store and connects    *)
(* the blocks after its height again.                                      *)
Crash ==
    /\ crashes < MaxCrashes
    /\ \E m \in {man, old}, lost \in SUBSET (DOMAIN disk \ names) :
        /\ disk' = [i \in (DOMAIN disk \ lost) \cap Used(m) |-> disk[i]]
        /\ base' = m /\ man' = m /\ old' = m
        /\ names' = Used(m)
        /\ inMem' = Len(chain) - m.h
    /\ lock' = "none"
    /\ bury' = None /\ undo' = None /\ merge' = None /\ snap' = None
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<chain, next>>

Next ==
    \/ Connect \/ Disconnect \/ StartBury \/ StartUndo \/ StartMerge
    \/ \E k \in Tasks :
        ListWrite(k) \/ NameSync(k) \/ Rename(k) \/ Durable(k) \/ Install(k)
    \/ Delete \/ DeleteEarly \/ Open \/ Release \/ Crash

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Whatever a crash leaves can be opened: all files that a manifest names  *)
(* are there, with their content.                                          *)
Recoverable ==
    \A m \in {man, old} : \A f \in Used(m) :
        f \in names /\ f \in DOMAIN disk /\ disk[f].synced

(* It holds the coins after some block of the node's chain, and the lists  *)
(* of spent coins say the same as the bits in memory.                      *)
Consistent ==
    \A m \in {man, old} :
        /\ m.h <= Len(chain)
        /\ Used(m) \subseteq DOMAIN disk
        /\ {l \in UNION {disk[f].data : f \in m.lists} : l[1] \in m.runs}
            = m.spent
        /\ Stored(m) = At(chain, m.h)

(* Lookups give the coins after the node's newest block.                   *)
Current ==
    LET mem == SubSeq(chain, Len(chain) - inMem + 1, Len(chain)) IN
    /\ base.runs \subseteq DOMAIN disk
    /\ base.h + inMem = Len(chain)
    /\ Apply(Stored(base), mem, 1) = Tip

(* An unspent coin is in one run only.                                     *)
Once ==
    \A r, s \in base.runs : r # s => Live(base, r) \cap Live(base, s) = {}

(* A reader goes on seeing what it saw at first.                           *)
Stable ==
    snap.pc = "open" =>
        /\ snap.base.runs \subseteq DOMAIN disk
        /\ Apply(Stored(snap.base), snap.mem, 1) = snap.want

Symmetry == Permutations(Coins)
=============================================================================
