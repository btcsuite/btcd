import Std

namespace AddrV2

def applySwap (xs : Array Nat) (choice : Nat × Nat) : Array Nat :=
  xs.swapIfInBounds choice.1 choice.2

theorem swap_preserves (xs : Array Nat) (choice : Nat × Nat) :
    (applySwap xs choice).Perm xs := by
  unfold applySwap Array.swapIfInBounds
  split
  · split
    · exact Array.swap_perm _ _
    · exact .rfl
  · exact .rfl

def shuffle (xs : Array Nat) (choices : List (Nat × Nat)) : Array Nat :=
  choices.foldl applySwap xs

theorem shuffle_preserves (choices : List (Nat × Nat)) (xs : Array Nat) :
    (shuffle xs choices).Perm xs := by
  induction choices generalizing xs with
  | nil => exact .rfl
  | cons choice rest ih =>
    exact (ih (applySwap xs choice)).trans (swap_preserves xs choice)

theorem sampled_distinct (choices : List (Nat × Nat)) (xs : Array Nat)
    (limit : Nat) (h : xs.toList.Nodup) :
    ((shuffle xs choices).toList.take limit).Nodup := by
  apply (List.take_sublist limit _).nodup
  exact (Array.perm_iff_toList_perm.mp (shuffle_preserves choices xs)).symm.nodup h

theorem sample_size (choices : List (Nat × Nat)) (xs : Array Nat) (limit : Nat) :
    ((shuffle xs choices).toList.take limit).length = min limit xs.size := by
  simp only [List.length_take, Array.length_toList]
  rw [(shuffle_preserves choices xs).size_eq]

def brokenSwap (xs : Array Nat) (i j : Nat) : Array Nat :=
  (xs.set! i xs[j]!).set! j xs[j]!

theorem old_swap_loses_entry : brokenSwap #[0, 1] 0 1 = #[1, 1] := by decide


end AddrV2
