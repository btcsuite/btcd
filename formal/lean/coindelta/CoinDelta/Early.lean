import CoinDelta.Theorems

/-!
# Resolving spends early

The merges of a long chain end with a few very heavy ones, and only those match
a late spend with an early coin. `coindelta.Store.Resolve` finds the match
sooner: it looks for the coin in the ranges below the spend, before those have
been merged with each other. This file proves that it finds what the merge would
have found.
-/

namespace CoinDelta

/-- The coin that a range leaves unspent, if its delta exists. -/
def Tree.coin (t : Tree) : Option Nat :=
  match Entry.eval t with
  | .ok (g, _) => g.create
  | .error _ => none

/-- Some ranges in the order of the chain, merged into one. -/
def merged : List Tree → Tree
  | [] => .empty
  | t :: ts => .node t (merged ts)

/-- What a merge does to the coin: the left one survives unless it is spent. -/
theorem mul_create {a b g : Entry} {m : List Match}
    (h : a.mul b = .ok (g, m)) (c : Nat) (hc : g.create = some c) :
    a.create = some c ∨ b.create = some c := by
  obtain ⟨as, ac⟩ := a
  obtain ⟨bs, bc⟩ := b
  cases as <;> cases ac <;> cases bs <;> cases bc <;>
    simp_all [Entry.mul] <;>
    (obtain ⟨rfl, _⟩ := h; simp_all)

/-- A coin that is left was created. -/
theorem coin_created (t : Tree) {g : Entry} {ms : List Match} {c : Nat}
    (h : Entry.eval t = .ok (g, ms)) (hc : g.create = some c) :
    1 ≤ creates t.ops := by
  induction t generalizing g ms with
  | empty =>
    simp only [Entry.eval, Except.ok.injEq, Prod.mk.injEq] at h
    obtain ⟨rfl, _⟩ := h
    simp at hc
  | leaf op =>
    cases op <;> simp only [Entry.eval, Entry.ofOp, Except.ok.injEq,
      Prod.mk.injEq] at h <;> obtain ⟨rfl, _⟩ := h
    · simp [Tree.ops, creates]
    · simp at hc
  | node l r ihl ihr =>
    simp only [Entry.eval] at h
    split at h
    · simp at h
    · rename_i a la hl
      split at h
      · simp at h
      · rename_i b lb hr
        split at h
        · simp at h
        · rename_i e m hm
          simp only [Except.ok.injEq, Prod.mk.injEq] at h
          obtain ⟨rfl, _⟩ := h
          simp only [Tree.ops, creates_append]
          rcases mul_create hm c hc with ha | hb
          · have := ihl hl ha; omega
          · have := ihr hr hb; omega

theorem no_coin {t : Tree} (h : creates t.ops = 0) : t.coin = none := by
  unfold Tree.coin
  split
  · rename_i g ms he
    cases hc : g.create with
    | none => rfl
    | some c => have := coin_created t he hc; omega
  · rfl

theorem no_coins (ts : List Tree) (h : creates (merged ts).ops = 0) :
    ts.filterMap Tree.coin = [] := by
  induction ts with
  | nil => rfl
  | cons t ts ih =>
    simp only [merged, Tree.ops, creates_append] at h
    rw [List.filterMap_cons, no_coin (by omega), ih (by omega)]

/-- **An early match is the match of the merge.** Take the ranges below a spend,
which together create the outpoint at most once. If merging them would leave the
coin `c`, then `c` is the one coin found by looking into each of them. -/
theorem early (ts : List Tree) {g : Entry} {ms : List Match} {c : Nat}
    (hu : creates (merged ts).ops ≤ 1)
    (h : Entry.eval (merged ts) = .ok (g, ms)) (hc : g.create = some c) :
    ts.filterMap Tree.coin = [c] := by
  induction ts generalizing g ms with
  | nil =>
    simp only [merged, Entry.eval, Except.ok.injEq, Prod.mk.injEq] at h
    obtain ⟨rfl, _⟩ := h
    simp at hc
  | cons t ts ih =>
    simp only [merged, Tree.ops, creates_append] at hu
    simp only [merged, Entry.eval] at h
    split at h
    · simp at h
    · rename_i a la hl
      split at h
      · simp at h
      · rename_i b lb hr
        split at h
        · simp at h
        · rename_i e m hm
          simp only [Except.ok.injEq, Prod.mk.injEq] at h
          obtain ⟨rfl, _⟩ := h
          rcases mul_create hm c hc with ha | hb
          · have h1 := coin_created t hl ha
            have h2 : t.coin = some c := by simp [Tree.coin, hl, ha]
            rw [List.filterMap_cons, h2, no_coins ts (by omega)]
          · have h1 := coin_created (merged ts) hr hb
            rw [List.filterMap_cons, no_coin (t := t) (by omega)]
            exact ih (by omega) hr hb

end CoinDelta
