# ADDRV2 sampling model

`Spec.lean` has the proofs, `Vectors.lean` generates the cases that the Go
test replays, and `check.sh` builds both, audits the axioms and runs the test.
The proofs are about the model, not the Go code.
