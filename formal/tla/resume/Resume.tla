------------------------------- MODULE Resume --------------------------------
(***************************************************************************)
(* The checkpoints of blockchain/deltasync, which let a sync go on after a   *)
(* crash. Blocks become deltas, deltas are merged, and each match of an      *)
(* input with its coin goes to the log of the window that the spending block *)
(* is in. A window whose blocks have all coins is checked. Meanwhile a       *)
(* checkpoint collects what is on disk already and names it in a manifest.   *)
(* A crash may come at any time, and loses every write that was not synced.  *)
(*                                                                         *)
(* If the node prunes, each checkpoint ends with the deletion of blocks that  *)
(* nothing needs any more, not even after a crash.                           *)
(*                                                                         *)
(* The claims are that a sync only succeeds if every block was checked with  *)
(* all of its coins, that a valid chain is never rejected, that a manifest   *)
(* never names something that is gone, and that the sync ends.               *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

CONSTANTS
    Last,          \* The height that the tip can grow to.
    FirstTip,      \* The tip of the first run.
    Size,          \* The number of heights in a window.
    Src(_),        \* The height of the coin that a block spends, or 0.
    DeltasFirst,   \* The deltas are chosen before the logs are synced.
    WindowsFirst,  \* The windows are chosen before the blocks and journals
                   \* are synced.
    SyncLogs,      \* The logs are synced.
    SyncStore,     \* The blocks and journals are synced.
    SyncManifest,  \* Files are only deleted once the manifest is synced.
    KeepDeltas,    \* A merged delta stays while a manifest names it.
    KeepLogs,      \* The log of a checked window stays until a manifest says
                   \* that the window is checked.
    Prunes,        \* Blocks are deleted.
    JoinedOnly,    \* A block is only deleted once it is in a saved delta.
    SavedFirst,    \* Blocks are deleted after the manifest is synced.
    FullOnly       \* A window that the tip cuts off is never saved as checked.

None == 0
Range(r) == r[1]..(r[2] - 1)
Cover(S) == UNION {Range(r) : r \in S}
WindowOf(h) == (h - 1) \div Size
Window(w) == (w * Size + 1)..((w + 1) * Size)
Spends(H) == {h \in H : Src(h) # None}

VARIABLES
    tip,
    mode,       \* "down", "run", "done", "rejected" or "lost".
    blocks, blocksD,      \* Stored blocks, and those that survive a crash.
    journal, journalD,    \* The same for the spend journal.
    log, logD,            \* The same for the matches, each named by its
                          \* spender.
    live,       \* The ranges that there is a delta for.
    files,      \* The ranges whose delta is on disk. It is synced before
                \* the engine knows of it.
    matched,    \* The inputs that no delta needs a coin for any more, or whose
                \* match this run has reported.
    checked,    \* The windows that are done.
    manifest, manifestD,
    cp,         \* The checkpoint in progress.
    gone,       \* The blocks that were deleted, together with their entries
                \* in the spend journal. This is durable at once.
    truth       \* The blocks that passed all checks. No code can see this.

vars == <<tip, mode, blocks, blocksD, journal, journalD, log, logD, live,
          files, matched, checked, manifest, manifestD, cp, gone, truth>>

NoManifest == [deltas |-> {}, windows |-> {}, log |-> {}]
Idle == [step |-> "idle", deltas |-> {}, windows |-> {}, log |-> {}]
Heights == 1..tip
Windows == {WindowOf(h) : h \in Heights}

Init ==
    /\ tip = FirstTip
    /\ mode = "down"
    /\ blocks = {} /\ blocksD = {}
    /\ journal = {} /\ journalD = {}
    /\ log = {} /\ logD = {}
    /\ live = {} /\ files = {}
    /\ matched = {} /\ checked = {}
    /\ manifest = NoManifest /\ manifestD = NoManifest
    /\ cp = Idle
    /\ gone = {}
    /\ truth = {}

(* A crash. What was written but not synced is lost in the worst case. The    *)
(* new manifest may or may not have replaced the old one.                     *)
Crash ==
    /\ mode = "run"
    /\ mode' = "down"
    /\ blocks' = blocksD
    /\ journal' = journalD
    /\ log' = logD
    /\ live' = {} /\ matched' = {} /\ checked' = {}
    /\ cp' = Idle
    /\ \E m \in {manifest, manifestD} : manifest' = m /\ manifestD' = m
    /\ UNCHANGED <<tip, blocksD, journalD, logD, files, gone, truth>>

(* The blocks that a sync which goes on from a manifest can do without.       *)
Released(m) == {h \in UNION {Window(w) : w \in m.windows} :
                JoinedOnly => h \in Cover(m.deltas)}

(* New. Files that the manifest doesn't name are deleted, and so is the end   *)
(* of a log that it doesn't cover. Every match between the blocks of a saved  *)
(* delta is in the logs, and the others will be reported again.               *)
Resume ==
    /\ mode = "down"
    /\ \E t \in tip..Last : tip' = t
    /\ IF /\ manifest.deltas \subseteq files
          /\ manifest.log \subseteq log
          /\ Cover(manifest.deltas) \subseteq blocks \cup Released(manifest)
          /\ UNION {Window(w) : w \in manifest.windows} \cap 1..tip'
             \subseteq journal \cup (gone \cap Cover(manifest.deltas))
       THEN mode' = "run"
       ELSE mode' = "lost"
    /\ live' = manifest.deltas
    /\ files' = manifest.deltas
    /\ matched' = {h \in Spends(Cover(manifest.deltas)) :
                   \E r \in manifest.deltas : {h, Src(h)} \subseteq Range(r)}
    /\ checked' = manifest.windows
    /\ log' = manifest.log
    /\ logD' = logD \cap manifest.log
    /\ UNCHANGED <<blocks, blocksD, journal, journalD, manifest, manifestD,
                   cp, gone,
                   truth>>

(* A block arrives and is stored, or is there already. Then it becomes a      *)
(* delta in memory.                                                           *)
Store(h) ==
    /\ mode = "run"
    /\ h \in Heights \ (blocks \cup Cover(live))
    /\ blocks' = blocks \cup {h}
    /\ UNCHANGED <<tip, mode, blocksD, journal, journalD, log, logD, live,
                   files, matched, checked, manifest, manifestD, cp, gone,
                   truth>>

Build(h) ==
    /\ mode = "run"
    /\ h \in (blocks \cap Heights) \ Cover(live)
    /\ live' = live \cup {<<h, h + 1>>}
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, log, logD,
                   files, matched, checked, manifest, manifestD, cp, gone,
                   truth>>

(* A merge or a resolve reports a match, which is long before a merge is      *)
(* done. The window ignores it if it is checked already.                      *)
Match(h) ==
    /\ mode = "run"
    /\ h \in Spends(Cover(live)) \ matched
    /\ Src(h) \in Cover(live)
    /\ matched' = matched \cup {h}
    /\ log' = IF WindowOf(h) \in checked THEN log ELSE log \cup {h}
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, logD, live,
                   files, checked, manifest, manifestD, cp, gone,
                   truth>>

(* A merge has ended. A large result goes to a file. If its operands are on    *)
(* disk since they were large, it is one too. A checkpoint of a pruning node  *)
(* also writes small ones.                                                    *)
Pinned == manifest.deltas \cup manifestD.deltas \cup cp.deltas

Merge(a, b) ==
    /\ mode = "run"
    /\ a[2] = b[1]
    /\ {h \in Spends(Range(b)) : Src(h) \in Range(a)} \subseteq matched
    /\ live' = (live \ {a, b}) \cup {<<a[1], b[2]>>}
    /\ \E spill \in {TRUE} \cup (IF Prunes \/ {a, b} \cap files = {}
                                    THEN {FALSE} ELSE {}) :
        files' = (files \ ({a, b} \ (IF KeepDeltas THEN Pinned ELSE {})))
                 \cup (IF spill THEN {<<a[1], b[2]>>} ELSE {})
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, log, logD,
                   matched, checked, manifest, manifestD, cp, gone,
                   truth>>

(* A window has all of its coins. Its blocks are read from the store and its  *)
(* matches from the log, so without one of them a valid block would fail.     *)
Check(w) ==
    LET H == Window(w) \cap Heights IN
    /\ mode = "run"
    /\ w \in Windows \ checked
    /\ H \subseteq Cover(live)
    /\ Spends(H) \subseteq matched
    /\ IF H \subseteq blocks /\ Spends(H) \subseteq log
       THEN /\ checked' = checked \cup {w}
            /\ truth' = truth \cup H
            /\ journal' = journal \cup H
            /\ mode' = mode
            /\ IF KeepLogs THEN UNCHANGED <<log, logD>>
               ELSE log' = log \ H /\ logD' = logD \ H
       ELSE /\ mode' = "rejected"
            /\ UNCHANGED <<checked, truth, journal, log, logD, gone>>
    /\ UNCHANGED <<tip, blocks, blocksD, journalD, live, files, matched,
                   manifest, manifestD, cp, gone>>

(* The checkpoint, while everything else goes on.                             *)
(*                                                                          *)
(* Its steps in the right order: choose the deltas, choose the windows, sync  *)
(* the logs, sync the store, write the manifest, sync it, delete.             *)
Order ==
    LET d == IF DeltasFirst THEN <<"deltas", "logs">> ELSE <<"logs", "deltas">>
        w == IF WindowsFirst THEN <<"windows", "store">>
             ELSE <<"store", "windows">>
        m == IF SyncManifest THEN <<"sync", "delete">>
             ELSE <<"delete", "sync">>
        o == <<d[1], w[1], d[2], w[2], "write", m[1], m[2]>>
    IN  IF ~Prunes THEN o
        ELSE IF SavedFirst THEN Append(o, "release")
        ELSE <<d[1], w[1], d[2], w[2], "write", "release", m[1], m[2]>>

Turn(step) ==
    /\ mode = "run"
    /\ LET n == CHOOSE i \in 1..Len(Order) : Order[i] = step IN
        cp.step = (IF n = 1 THEN "idle" ELSE Order[n - 1])

After(step) ==
    IF step = Order[Len(Order)] THEN Idle ELSE [cp EXCEPT !.step = step]

Saved(w) == FullOnly => Window(w) \subseteq Heights

ChooseDeltas ==
    /\ Turn("deltas")
    /\ LET D == IF Prunes THEN live ELSE live \cap files IN
        /\ cp' = [cp EXCEPT !.step = "deltas", !.deltas = D]
        /\ files' = files \cup D
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, log, logD,
                   live, matched, checked, manifest, manifestD, gone,
                   truth>>

ChooseWindows ==
    /\ Turn("windows")
    /\ cp' = [cp EXCEPT !.step = "windows",
                        !.windows = {w \in checked : Saved(w)}]
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, log, logD,
                   live, files, matched, checked, manifest, manifestD, gone,
                   truth>>

SyncTheLogs ==
    /\ Turn("logs")
    /\ cp' = [cp EXCEPT !.step = "logs", !.log = log]
    /\ logD' = IF SyncLogs THEN log ELSE logD
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, log, live,
                   files, matched, checked, manifest, manifestD, gone,
                   truth>>

SyncTheStore ==
    /\ Turn("store")
    /\ cp' = [cp EXCEPT !.step = "store"]
    /\ blocksD' = IF SyncStore THEN blocks ELSE blocksD
    /\ journalD' = IF SyncStore THEN journal ELSE journalD
    /\ UNCHANGED <<tip, mode, blocks, journal, log, logD, live, files, matched,
                   checked, manifest, manifestD, gone,
                   truth>>

(* The logs of the windows that are saved as checked are not needed.          *)
InWindows(H, W) == {h \in H : WindowOf(h) \in W}

WriteManifest ==
    /\ Turn("write")
    /\ manifest' = [deltas |-> cp.deltas, windows |-> cp.windows,
                    log |-> cp.log \ InWindows(cp.log, cp.windows)]
    /\ cp' = [cp EXCEPT !.step = "write"]
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, log, logD,
                   live, files, matched, checked, manifestD, gone,
                   truth>>

SyncTheManifest ==
    /\ Turn("sync")
    /\ manifestD' = manifest
    /\ cp' = After("sync")
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, log, logD,
                   live, files, matched, checked, manifest, gone, truth>>

Delete ==
    /\ Turn("delete")
    /\ files' = files \cap (live \cup manifest.deltas)
    /\ log' = log \ InWindows(log, manifest.windows)
    /\ logD' = logD \ InWindows(logD, manifest.windows)
    /\ cp' = After("delete")
    /\ UNCHANGED <<tip, mode, blocks, blocksD, journal, journalD, live,
                   matched, checked, manifest, manifestD, gone,
                   truth>>

(* Whole files are deleted, so other blocks may stay for a while.             *)
Release ==
    /\ Prunes
    /\ Turn("release")
    /\ \E G \in SUBSET (Released(manifest) \cap blocks) :
        /\ blocks' = blocks \ G /\ blocksD' = blocksD \ G
        /\ journal' = journal \ G /\ journalD' = journalD \ G
        /\ gone' = gone \cup G
    /\ cp' = After("release")
    /\ UNCHANGED <<tip, mode, log, logD, live, files, matched, checked,
                   manifest, manifestD, truth>>

Checkpoint == ChooseDeltas \/ ChooseWindows \/ SyncTheLogs \/ SyncTheStore
              \/ WriteManifest \/ SyncTheManifest \/ Delete \/ Release

(* One delta covers the chain, and every window is checked.                   *)
Finish ==
    /\ mode = "run"
    /\ live = {<<1, tip + 1>>}
    /\ checked = Windows
    /\ mode' = IF Heights \subseteq (journal \cap blocks) \cup gone
               THEN "done" ELSE "rejected"
    /\ UNCHANGED <<tip, blocks, blocksD, journal, journalD, log, logD, live,
                   files, matched, checked, manifest, manifestD, cp, gone,
                   truth>>

Work == Resume \/ Finish
        \/ \E h \in 1..Last : Store(h) \/ Build(h) \/ Match(h)
        \/ \E a, b \in live : Merge(a, b)
        \/ \E w \in 0..Last : Check(w)

Next == Work \/ Checkpoint \/ Crash

(* Crashes stop some day. The sync ends even if checkpoints go on forever.    *)
Fairness == WF_vars(Work)

Spec == Init /\ [][Next]_vars /\ Fairness /\ <>[][~Crash]_vars

Sound == mode = "done" => Heights \subseteq truth
Accepts == mode # "rejected"
Kept == mode # "lost"
Complete == <>[](mode = "done")

(* Chains to try. In the first one inputs reach back over windows and over    *)
(* each other, and in the second one every block spends from the one before.  *)
Crossed(h) == CASE h = 3 -> 1 [] h = 4 -> 2 [] h = 5 -> 3 [] OTHER -> 0
Chained(h) == h - 1
=============================================================================
