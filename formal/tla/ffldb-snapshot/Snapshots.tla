----------------------------- MODULE Snapshots -----------------------------
EXTENDS Naturals, TLC
CONSTANTS Version, Before, Committed
ASSUME Version \in {"Baseline", "Locked", "UnlockedCanary"}
VARIABLES disk, cachePresent, reader, diskCopy, hasCacheCopy, lock, writer
vars == <<disk, cachePresent, reader, diskCopy, hasCacheCopy, lock, writer>>

(* The logical write completed before the read begins. It is initially in
   the cache. One flush copies it to disk, then clears the cache roots. *)
Init == /\ disk = Before /\ cachePresent = TRUE
        /\ reader = "idle" /\ diskCopy = Before /\ hasCacheCopy = FALSE
        /\ lock = FALSE /\ writer = "idle"

CaptureDisk ==
  /\ reader = "idle"
  /\ diskCopy' = disk
  /\ reader' = "disk"
  /\ lock' = (Version = "Locked")
  /\ UNCHANGED <<disk, cachePresent, hasCacheCopy, writer>>

CaptureRoots ==
  /\ reader = "disk"
  /\ hasCacheCopy' = cachePresent
  /\ reader' = "complete"
  /\ lock' = FALSE
  /\ UNCHANGED <<disk, cachePresent, diskCopy, writer>>

CommitDisk ==
  /\ writer = "idle"
  /\ disk' = Committed
  /\ writer' = "committed"
  /\ UNCHANGED <<cachePresent, reader, diskCopy, hasCacheCopy, lock>>

ClearRoots ==
  /\ writer = "committed"
  /\ ~lock
  /\ cachePresent' = FALSE
  /\ writer' = "complete"
  /\ UNCHANGED <<disk, reader, diskCopy, hasCacheCopy, lock>>

Next == CaptureDisk \/ CaptureRoots \/ CommitDisk \/ ClearRoots
Spec == Init /\ [][Next]_vars
CapturedValue == IF hasCacheCopy THEN Committed ELSE diskCopy
CapturedValueCorrect == reader = "complete" => CapturedValue = Committed
=============================================================================
