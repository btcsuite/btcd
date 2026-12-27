/-!
# Amounts can be added up in any order

`coindelta.Ledger` adds the coins of a transaction's inputs as they are
matched, and refuses a sum above the money supply. Sequential validation does
the same in the order of the inputs. The two agree.
-/

namespace CoinDelta

/-- `Ledger.Record`: add a coin, unless the sum gets too large. -/
def addCapped (cap : Nat) (acc : Option Nat) (x : Nat) : Option Nat :=
  match acc with
  | none => none
  | some a => if a + x ≤ cap then some (a + x) else none

theorem foldl_none (cap : Nat) (xs : List Nat) :
    xs.foldl (addCapped cap) none = none := by
  induction xs with
  | nil => rfl
  | cons x xs ih => simpa [addCapped] using ih

theorem foldl_capped (cap : Nat) (xs : List Nat) (a : Nat) (ha : a ≤ cap) :
    xs.foldl (addCapped cap) (some a) =
      if a + xs.sum ≤ cap then some (a + xs.sum) else none := by
  induction xs generalizing a with
  | nil => simp [ha]
  | cons x xs ih =>
    rw [List.sum_cons, List.foldl_cons]
    by_cases h : a + x ≤ cap
    · have hx : addCapped cap (some a) x = some (a + x) := by
        simp [addCapped, h]
      rw [hx, ih _ h, Nat.add_assoc]
    · have hx : addCapped cap (some a) x = none := by simp [addCapped, h]
      have h' : ¬a + (x + xs.sum) ≤ cap := by omega
      rw [hx, foldl_none]
      simp [h']

/-- **Order independence of the sums.** -/
theorem ledger_order (cap : Nat) {xs ys : List Nat} (h : xs.Perm ys) :
    xs.foldl (addCapped cap) (some 0) = ys.foldl (addCapped cap) (some 0) := by
  rw [foldl_capped _ _ _ (Nat.zero_le _), foldl_capped _ _ _ (Nat.zero_le _),
    h.sum_nat]

end CoinDelta
