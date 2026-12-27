import CoinDelta.Model

/-!
Prints the test vectors that `TestLeanVectors` replays against the Go code:
every chain of up to five operations on one outpoint, split in every way. The
coins and the spenders are numbered by the position of their operation.
-/

open CoinDelta

def chains : Nat → List (List Bool)
  | 0 => [[]]
  | n + 1 => (chains n).flatMap fun c => [true :: c, false :: c]

def number (i : Nat) : List Bool → List Op
  | [] => []
  | true :: c => .create i :: number (i + 1) c
  | false :: c => .spend i :: number (i + 1) c

/-- Every binary tree over a list, with fuel for the recursion. -/
def splits : Nat → List Op → List Tree
  | 0, _ => []
  | _, [] => []
  | _, [op] => [.leaf op]
  | fuel + 1, ops =>
    (List.range (ops.length - 1)).flatMap fun i =>
      (splits fuel (ops.take (i + 1))).flatMap fun l =>
        (splits fuel (ops.drop (i + 1))).map fun r => .node l r

def showTree : Tree → String
  | .empty => "()"
  | .leaf (.create c) => s!"c{c}"
  | .leaf (.spend s) => s!"s{s}"
  | .node l r => s!"({showTree l} {showTree r})"

def showOpt : Option Nat → String
  | none => "-"
  | some n => toString n

def showMatches (ms : List Match) : String :=
  if ms.isEmpty then "-"
  else ",".intercalate (ms.map fun (c, s) => s!"{c}:{s}")

/-- One line: the tree, the verdict of the merges, and that of sequential
validation. -/
def line (t : Tree) : String :=
  let merged := match Entry.eval t with
    | .error .doubleSpend => "double-spend"
    | .error .duplicateCreate => "duplicate-create"
    | .ok (e, ms) => s!"{showOpt e.spend} {showOpt e.create} {showMatches ms}"
  let valid := match run t.ops none with
    | none => "invalid"
    | some (st, _) => s!"valid {showOpt st}"
  s!"{showTree t}|{merged}|{valid}"

def main : IO Unit := do
  for n in [1, 2, 3, 4, 5] do
    for c in chains n do
      for t in splits n (number 0 c) do
        IO.println (line t)
