# ffldb snapshot model

`Snapshots.tla` checks that a reader gets the disk snapshot and the cache roots
of one generation while a flush runs. `check.sh` runs the model with TLC 1.7.4
and then replays the same overlap against the Go code, with scheduling hooks
that exist only in a build overlay.

The model covers one committed value, one read and one flush. It says nothing
about crash recovery.
