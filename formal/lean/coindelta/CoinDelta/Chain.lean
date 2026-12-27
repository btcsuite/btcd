import CoinDelta.Theorems

/-!
# From one outpoint to the whole UTXO set

A chain is valid if and only if it is valid for each outpoint. This is why a
delta can be cut into shards that are merged in parallel, and why the theorems
about one outpoint are enough.
-/

namespace CoinDelta

/-- The unspent coin of every outpoint. -/
abbrev Utxos := Nat → Option Nat

def Utxos.set (u : Utxos) (k : Nat) (v : Option Nat) : Utxos :=
  fun k' => if k' = k then v else u k'

/-- Sequential validation of a chain that touches any number of outpoints. -/
def runAll : List (Nat × Op) → Utxos → Option Utxos
  | [], u => some u
  | (k, op) :: ops, u =>
    match step (u k) op with
    | none => none
    | some (v, _) => runAll ops (u.set k v)

/-- The operations on one outpoint. -/
def proj (k : Nat) : List (Nat × Op) → List Op
  | [] => []
  | (k', op) :: ops => if k' = k then op :: proj k ops else proj k ops

theorem runAll_iff (ops : List (Nat × Op)) (u u' : Utxos) :
    runAll ops u = some u' ↔
      ∀ k, ∃ ms, run (proj k ops) (u k) = some (u' k, ms) := by
  induction ops generalizing u with
  | nil =>
    simp only [runAll, proj, run, Option.some.injEq, Prod.mk.injEq]
    constructor
    · rintro rfl k; exact ⟨[], rfl, rfl⟩
    · intro h; funext k; exact (h k).choose_spec.1
  | cons x ops ih =>
    obtain ⟨k, op⟩ := x
    simp only [runAll]
    cases hs : step (u k) op with
    | none =>
      simp only [reduceCtorEq, false_iff]
      intro h
      obtain ⟨ms, h⟩ := h k
      simp [proj, run, hs] at h
    | some w =>
      obtain ⟨v, m⟩ := w
      simp only [ih]
      constructor
      · intro h k'
        obtain ⟨ms, h⟩ := h k'
        by_cases hk : k = k'
        · subst hk
          simp only [Utxos.set, ite_true] at h
          exact ⟨m ++ ms, by simp [proj, run, hs, h]⟩
        · have hk' : ¬k' = k := fun h => hk h.symm
          simp only [Utxos.set, hk', ite_false] at h
          exact ⟨ms, by simp [proj, hk, h]⟩
      · intro h k'
        obtain ⟨ms, h⟩ := h k'
        by_cases hk : k = k'
        · subst hk
          simp only [proj, ite_true, run, hs] at h
          simp only [Utxos.set, ite_true]
          cases hr : run (proj k ops) v with
          | none => simp [hr] at h
          | some z =>
            refine ⟨z.2, ?_⟩
            simp only [hr, Option.some.injEq, Prod.mk.injEq] at h
            simp [← h.1]
        · have hk' : ¬k' = k := fun h => hk h.symm
          simp only [proj, hk, ite_false] at h
          exact ⟨ms, by simp [Utxos.set, hk', h]⟩

/-- **The delta decides the chain.** Take a chain from the first block on that
creates no outpoint twice. Split and merge it in any way, which need not even
be the same way for each outpoint. The chain is valid with UTXO set `u` if and
only if every merge succeeds, no spend is left, and the creates that are left
are `u`. -/
theorem delta_decides (ops : List (Nat × Op)) (t : Nat → Tree) (u : Utxos)
    (ht : ∀ k, (t k).ops = proj k ops)
    (hc : ∀ k, creates (proj k ops) ≤ 1) :
    runAll ops (fun _ => none) = some u ↔
      ∀ k, ∃ ms, Entry.eval (t k) = .ok (⟨none, u k⟩, ms) := by
  rw [runAll_iff]
  constructor
  · intro h k
    obtain ⟨ms, h⟩ := h k
    exact ⟨ms, complete (by rw [ht]; exact h)⟩
  · intro h k
    obtain ⟨ms, h⟩ := h k
    exact ⟨ms, by rw [← ht]; exact sound (by rw [ht]; exact hc k) h⟩

end CoinDelta
