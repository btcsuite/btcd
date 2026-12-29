import CoinDelta.Theorems

/-!
# Starting from the coins of an older block

A node that was offline has the unspent coins of the last block it saw. The
merges then cover the new blocks only, and the spends that are left over are
looked up in these coins. `base` is what one outpoint has there.

The condition that no outpoint is created twice now has a second part: an
outpoint that the base has is not created again. `deltasync.Pipeline` checks
this for coinbases, which are the only transactions that could.
-/

namespace CoinDelta

/-- The base as the delta of everything before the new blocks. -/
def baseTree : Option Nat → Tree
  | none => .empty
  | some c => .leaf (.create c)

/-- What looking up the spends in the base finds, each leaf on its own. -/
def lookups (base : Option Nat) (ops : List Op) : List Match :=
  ops.filterMap fun op =>
    match op, base with
    | .spend s, some c => some (c, s)
    | _, _ => none

theorem run_base (base : Option Nat) (ops : List Op) :
    run ((baseTree base).ops ++ ops) none = run ops base := by
  cases base with
  | none => rfl
  | some c =>
    simp only [baseTree, Tree.ops, List.cons_append, List.nil_append, run, step]
    cases run ops (some c) <;> rfl

theorem creates_base (base : Option Nat) (t : Tree)
    (hc : creates t.ops ≤ 1) (hb : base ≠ none → creates t.ops = 0) :
    creates (Tree.node (baseTree base) t).ops ≤ 1 := by
  cases base with
  | none => simpa [baseTree, Tree.ops] using hc
  | some c =>
    have h := hb (by simp)
    simp [baseTree, Tree.ops, creates, h]

/-- **Catching up decides the new blocks.** However the new blocks are split
and merged, they are valid on top of the base if and only if the merges succeed
and what is left can be merged with the base so that no spend remains. The state
and the matches are those of validating them one operation after another. -/
theorem from_base (base : Option Nat) (t : Tree)
    (hc : creates t.ops ≤ 1) (hb : base ≠ none → creates t.ops = 0)
    (st : Option Nat) (ms : List Match) :
    run t.ops base = some (st, ms) ↔
      ∃ g new old, Entry.eval t = .ok (g, new) ∧
        Entry.mul ⟨none, base⟩ g = .ok (⟨none, st⟩, old) ∧
        ms = old ++ new := by
  have hbase : Entry.eval (baseTree base) = .ok (⟨none, base⟩, []) := by
    cases base <;> rfl
  have key : run t.ops base = some (st, ms) ↔
      Entry.eval (.node (baseTree base) t) = .ok (⟨none, st⟩, ms) := by
    constructor
    · intro h
      exact complete (by simpa only [Tree.ops, run_base] using h)
    · intro h
      have := sound (creates_base base t hc hb) h
      simpa only [Tree.ops, run_base] using this
  rw [key]
  simp only [Entry.eval, hbase]
  cases ht : Entry.eval t with
  | error e => simp
  | ok x =>
    obtain ⟨g, new⟩ := x
    cases hm : Entry.mul ⟨none, base⟩ g with
    | error e => simp [hm]
    | ok y =>
      obtain ⟨g', old⟩ := y
      simp only [hm, List.nil_append, Except.ok.injEq, Prod.mk.injEq]
      constructor
      · rintro ⟨rfl, rfl⟩
        exact ⟨g, new, old, ⟨rfl, rfl⟩, by simp [hm], rfl⟩
      · rintro ⟨g1, new1, old1, ⟨rfl, rfl⟩, h, rfl⟩
        rw [hm] at h
        simp only [Except.ok.injEq, Prod.mk.injEq] at h
        obtain ⟨rfl, rfl⟩ := h
        exact ⟨rfl, rfl⟩

/-- **Looking up early is enough.** The matches with the base can be found leaf
by leaf, before anything is merged: they are the ones that the end finds. -/
theorem base_early (base : Option Nat) (t : Tree)
    (hc : creates t.ops ≤ 1) (hb : base ≠ none → creates t.ops = 0)
    {g g' : Entry} {new old : List Match}
    (ht : Entry.eval t = .ok (g, new))
    (hm : Entry.mul ⟨none, base⟩ g = .ok (g', old)) (hs : g'.spend = none) :
    lookups base t.ops = old := by
  cases base with
  | none =>
    have h0 : lookups none t.ops = [] := by
      unfold lookups
      induction t.ops with
      | nil => rfl
      | cons op ops ih => cases op <;> simp
    obtain ⟨gs, gc⟩ := g
    cases gs <;> cases gc <;> simp_all [Entry.mul]
  | some c =>
    obtain ⟨g's, st⟩ := g'
    subst hs
    have h := (from_base (some c) t hc hb st (old ++ new)).2
      ⟨g, new, old, ht, hm, rfl⟩
    have h0 := hb (by simp)
    -- Without a create, the new blocks spend the coin once or not at all.
    match hops : t.ops with
    | [] =>
      rw [hops] at h
      simp only [run, Option.some.injEq, Prod.mk.injEq] at h
      have : old = [] := (List.append_eq_nil_iff.1 h.2.symm).1
      simp [lookups, this]
    | .create d :: ops => simp [hops, creates] at h0
    | .spend s :: .create d :: ops => simp [hops, creates] at h0
    | .spend s :: .spend s' :: ops =>
      rw [hops] at h
      simp [run, step] at h
    | [.spend s] =>
      rw [hops] at h
      simp only [run, step, Option.some.injEq, Prod.mk.injEq,
        List.append_nil] at h
      obtain ⟨rfl, hms⟩ := h
      obtain ⟨gs, gc⟩ := g
      cases gs <;> cases gc <;> simp [Entry.mul] at hm
      obtain ⟨_, rfl⟩ := hm
      simp only [List.singleton_append, List.cons.injEq, Prod.mk.injEq] at hms
      simp [lookups, hms.1.2]

end CoinDelta
