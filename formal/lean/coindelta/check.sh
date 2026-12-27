#!/usr/bin/env bash
# Checks the Lean model of blockchain/coindelta: the proofs, the axioms they
# rest on, that the checked-in vectors are current, and that the Go code
# replays them.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"
scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT

lake build
lake env lean Axioms.lean > "${scratch}/axioms.txt"
diff -u axioms.txt "${scratch}/axioms.txt"
lake exe vectors > "${scratch}/vectors.txt"
diff -u vectors.txt "${scratch}/vectors.txt" | head -40

cd ../../..
go test ./blockchain/coindelta -count=1 -v -run '^TestLeanVectors$' |
    tee "${scratch}/go.txt"
grep -q '^--- PASS: TestLeanVectors' "${scratch}/go.txt"
