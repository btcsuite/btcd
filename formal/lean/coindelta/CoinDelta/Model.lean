/-!
# The model of one outpoint

A chain is a list of operations. Whether it is valid can be decided for each
outpoint on its own, so this file looks at a single one. `Chain.lean` puts the
outpoints back together.
-/

namespace CoinDelta

/-- What a chain does to one outpoint. The numbers name the coin that is
created and the input that spends it. -/
inductive Op where
  | create (coin : Nat)
  | spend (by_ : Nat)
  deriving DecidableEq, Repr

/-- A spend joined with the coin it spends. -/
abbrev Match := Nat × Nat

/-- The consensus rule: an output is created only while it is not unspent, and
spent only while it is. The state is the unspent coin, if there is one. -/
def step : Option Nat → Op → Option (Option Nat × List Match)
  | none, .create c => some (some c, [])
  | some _, .create _ => none
  | some c, .spend s => some (none, [(c, s)])
  | none, .spend _ => none

/-- Sequential validation, one operation after another. -/
def run : List Op → Option Nat → Option (Option Nat × List Match)
  | [], st => some (st, [])
  | op :: ops, st =>
    match step st op with
    | none => none
    | some (st', ms) =>
      match run ops st' with
      | none => none
      | some (st'', ms') => some (st'', ms ++ ms')

/-- A way to split a chain into ranges and to merge them again. -/
inductive Tree where
  | empty
  | leaf (op : Op)
  | node (l r : Tree)
  deriving Repr

def Tree.ops : Tree → List Op
  | .empty => []
  | .leaf op => [op]
  | .node l r => l.ops ++ r.ops

/-! ## The exact delta -/

/-- The net effect of a range on the outpoint, with nothing forgotten. -/
inductive Exact where
  /-- The range doesn't touch the outpoint. -/
  | id
  /-- The range needs the outpoint to be unspent, spends it with `s`, and
  leaves it as `post`. -/
  | need (s : Nat) (post : Option Nat)
  /-- The range needs the outpoint not to be unspent, and leaves it as
  `post`. -/
  | fresh (post : Option Nat)
  deriving DecidableEq, Repr

def Exact.ofOp : Op → Exact
  | .create c => .fresh (some c)
  | .spend s => .need s none

def Exact.mul : Exact → Exact → Option (Exact × List Match)
  | .id, e => some (e, [])
  | e, .id => some (e, [])
  | .need s none, .fresh p => some (.need s p, [])
  | .need s (some c), .need s' p => some (.need s p, [(c, s')])
  | .fresh none, .fresh p => some (.fresh p, [])
  | .fresh (some c), .need s p => some (.fresh p, [(c, s)])
  | .need _ none, .need _ _ => none
  | .need _ (some _), .fresh _ => none
  | .fresh none, .need _ _ => none
  | .fresh (some _), .fresh _ => none

/-- What the delta does to a state. -/
def Exact.act : Exact → Option Nat → Option (Option Nat × List Match)
  | .id, st => some (st, [])
  | .need s p, some c => some (p, [(c, s)])
  | .need _ _, none => none
  | .fresh p, none => some (p, [])
  | .fresh _, some _ => none

def Exact.eval : Tree → Option (Exact × List Match)
  | .empty => some (.id, [])
  | .leaf op => some (.ofOp op, [])
  | .node l r =>
    match Exact.eval l, Exact.eval r with
    | some (a, la), some (b, lb) =>
      match a.mul b with
      | some (e, m) => some (e, la ++ m ++ lb)
      | none => none
    | _, _ => none

/-! ## The delta that the Go code keeps -/

/-- Why a merge fails. -/
inductive Err where
  | doubleSpend
  | duplicateCreate
  deriving DecidableEq, Repr

/-- The entry of one outpoint in `coindelta.Delta`: at most one unresolved
spend, and at most one unspent create. An output that was created and spent
within the range leaves nothing behind, which is what keeps a delta small. -/
structure Entry where
  spend : Option Nat
  create : Option Nat
  deriving DecidableEq, Repr

def Entry.ofOp : Op → Entry
  | .create c => ⟨none, some c⟩
  | .spend s => ⟨some s, none⟩

/-- `coindelta.mergeRuns`, for one outpoint. It first joins the left create
with the right spend, then unites the creates that are left, and then the
spends that are left. -/
def Entry.mul (a b : Entry) : Except Err (Entry × List Match) :=
  let (ac, bs, ms) :=
    match a.create, b.spend with
    | some c, some s => (none, none, [(c, s)])
    | ac, bs => (ac, bs, [])
  match ac, b.create with
  | some _, some _ => .error .duplicateCreate
  | _, _ =>
    match a.spend, bs with
    | some _, some _ => .error .doubleSpend
    | _, _ => .ok (⟨a.spend.or bs, ac.or b.create⟩, ms)

def Entry.eval : Tree → Except Err (Entry × List Match)
  | .empty => .ok (⟨none, none⟩, [])
  | .leaf op => .ok (.ofOp op, [])
  | .node l r =>
    match Entry.eval l with
    | .error e => .error e
    | .ok (a, la) =>
      match Entry.eval r with
      | .error e => .error e
      | .ok (b, lb) =>
        match a.mul b with
        | .error e => .error e
        | .ok (g, m) => .ok (g, la ++ m ++ lb)

/-- Forget that a range needs an outpoint to be absent. -/
def Exact.erase : Exact → Entry
  | .id => ⟨none, none⟩
  | .need s p => ⟨some s, p⟩
  | .fresh p => ⟨none, p⟩

/-- How often a chain creates the outpoint. -/
def creates : List Op → Nat
  | [] => 0
  | .create _ :: ops => creates ops + 1
  | .spend _ :: ops => creates ops

end CoinDelta
