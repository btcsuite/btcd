#!/usr/bin/env bash
# Checks the Lean model of blockchain/indexstore: the proofs, and the axioms they
# rest on.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"
scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT

lake build
lake env lean Axioms.lean > "${scratch}/axioms.txt"
diff -u axioms.txt "${scratch}/axioms.txt"
