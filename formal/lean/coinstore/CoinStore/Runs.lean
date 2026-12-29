/-!
# Runs with spent bits

A run is a list of coins, each with a bit that says whether it is spent. The set
that a store holds is that of the coins without one. A merge writes the unspent
coins of some runs into a new run, and the bits that were set in the meantime are
carried over by position (`carry` in `blockchain/coinstore/bitmap.go`).

A coin here has two bits: `before` is whether it was spent when the merge began,
and `now` whether it is when the merge ends.
-/

namespace CoinStore

variable {κ : Type}

structure Coin (κ : Type) where
  key : κ
  before : Bool
  now : Bool

/-- The coins that a merge takes from a run. -/
def taken (r : List (Coin κ)) : List (Coin κ) := r.filter fun c => !c.before

/-- The unspent coins of a run at the end of the merge. -/
def live (r : List (Coin κ)) : List κ :=
  (r.filter fun c => !c.now).map Coin.key

/-- The first loop of `carry`: the ranks, among the coins that were taken, of
those that were spent since. `rank` is the number of coins taken so far. -/
def late : List (Coin κ) → Nat → List Nat
  | [], _ => []
  | c :: r, rank =>
    if c.before then late r rank
    else if c.now then rank :: late r (rank + 1)
    else late r (rank + 1)

/-- The ranks are exactly those of the taken coins that are spent now. -/
theorem mem_late (r : List (Coin κ)) (rank k : Nat) :
    k ∈ late r rank ↔
      rank ≤ k ∧ ∃ c, (taken r)[k - rank]? = some c ∧ c.now = true := by
  induction r generalizing rank with
  | nil => simp [late, taken]
  | cons c r ih =>
    unfold late
    by_cases hb : c.before = true
    · simp only [hb, ite_true]
      rw [ih]
      simp [taken, List.filter, hb]
    · have hb' : c.before = false := by simpa using hb
      have ht : taken (c :: r) = c :: taken r := by
        simp [taken, List.filter, hb']
      rw [ht]
      by_cases hn : c.now = true
      · simp only [hb', hn, Bool.false_eq_true, ite_false, ite_true,
          List.mem_cons]
        rw [ih]
        constructor
        · rintro (h | ⟨h, d, hd, hd'⟩)
          · subst h; exact ⟨Nat.le_refl _, c, by simp, hn⟩
          · refine ⟨by omega, d, ?_, hd'⟩
            have : k - rank = (k - (rank + 1)) + 1 := by omega
            rw [this]; simpa using hd
        · rintro ⟨h, d, hd, hd'⟩
          by_cases he : k = rank
          · exact Or.inl he
          · refine Or.inr ⟨by omega, d, ?_, hd'⟩
            have : k - rank = (k - (rank + 1)) + 1 := by omega
            rw [this] at hd; simpa using hd
      · have hn' : c.now = false := by simpa using hn
        simp only [hb', hn', Bool.false_eq_true, ite_false]
        rw [ih]
        constructor
        · rintro ⟨h, d, hd, hd'⟩
          refine ⟨by omega, d, ?_, hd'⟩
          have : k - rank = (k - (rank + 1)) + 1 := by omega
          rw [this]; simpa using hd
        · rintro ⟨h, d, hd, hd'⟩
          by_cases he : k = rank
          · subst he
            simp at hd
            subst hd
            rw [hn'] at hd'
            cases hd'
          · refine ⟨by omega, d, ?_, hd'⟩
            have : k - rank = (k - (rank + 1)) + 1 := by omega
            rw [this] at hd; simpa using hd

/-- The output of a merge: for each coin the run that it came from and its key.
The runs are numbered. -/
abbrev Output (κ : Type) := List (Nat × κ)

/-- What a merge guarantees: the coins from each run are those that were taken
from it, in their order. How the runs are interleaved doesn't matter. -/
def Merges (runs : Nat → List (Coin κ)) (out : Output κ) : Prop :=
  ∀ i, (out.filter fun p => p.1 == i).map Prod.snd = (taken (runs i)).map Coin.key

/-- The second loop of `carry`: walk the output, count the coins from each run,
and drop those whose rank is late. -/
def carried (runs : Nat → List (Coin κ)) : Output κ → (Nat → Nat) → List κ
  | [], _ => []
  | (i, k) :: out, seen =>
    let rest := carried runs out fun j => if j = i then seen j + 1 else seen j
    if seen i ∈ late (runs i) 0 then rest else k :: rest

/-- The coins with a rank from `n` on that are unspent at the end. -/
def liveFrom (r : List (Coin κ)) (n : Nat) : List κ :=
  (((taken r).drop n).filter fun c => !c.now).map Coin.key

theorem carried_filter [DecidableEq κ] (runs : Nat → List (Coin κ))
    (out : Output κ) (seen : Nat → Nat)
    (h : ∀ i, (out.filter fun p => p.1 == i).map Prod.snd =
      ((taken (runs i)).drop (seen i)).map Coin.key) (key : κ) (m : Nat)
    (hm : ∀ p ∈ out, p.1 < m) :
    (carried runs out seen).count key =
      ((List.range m).map fun i => (liveFrom (runs i) (seen i)).count key).sum := by
  induction out generalizing seen with
  | nil =>
    have hz : ∀ i, liveFrom (runs i) (seen i) = [] := by
      intro i
      have := h i
      simp at this
      have hd : (taken (runs i)).drop (seen i) = [] := by
        simpa using this
      simp [liveFrom, hd]
    simp only [carried, List.count_nil, hz]
    clear hm h hz
    induction m with
    | zero => rfl
    | succ m ih => rw [List.range_succ]; simp [← ih]
  | cons p out ih =>
    obtain ⟨i, k⟩ := p
    have hi := h i
    simp only [List.filter_cons, beq_self_eq_true, ite_true, List.map_cons] at hi
    -- The next coin of run i.
    cases hd : (taken (runs i)).drop (seen i) with
    | nil => rw [hd] at hi; simp at hi
    | cons c rest =>
      rw [hd] at hi
      simp only [List.map_cons, List.cons.injEq] at hi
      obtain ⟨hk, hrest⟩ := hi
      have hget : (taken (runs i))[seen i]? = some c := by
        have := congrArg (fun l => l[0]?) hd
        simpa using this
      have hdrop : (taken (runs i)).drop (seen i + 1) = rest := by
        rw [← List.drop_drop, hd]; rfl
      let seen' := fun j => if j = i then seen j + 1 else seen j
      have h' : ∀ j, (out.filter fun p => p.1 == j).map Prod.snd =
          ((taken (runs j)).drop (seen' j)).map Coin.key := by
        intro j
        by_cases hj : j = i
        · subst hj; simp only [seen', ite_true, hdrop]; exact hrest
        · have := h j
          have hne : (i == j) = false := by simp; omega
          simp only [List.filter_cons, hne] at this
          simpa [seen', hj] using this
      have hrec := ih seen' h' (fun p hp => hm p (List.mem_cons_of_mem _ hp))
      have him : i < m := hm (i, k) (List.mem_cons_self ..)
      have hlate : seen i ∈ late (runs i) 0 ↔ c.now = true := by
        rw [mem_late]
        simp [hget]
      -- Only the term of run i changes, by this coin.
      have hterm : (liveFrom (runs i) (seen i)).count key =
          (if c.now then 0 else if c.key = key then 1 else 0) +
            (liveFrom (runs i) (seen' i)).count key := by
        simp only [liveFrom, seen', ite_true, hdrop, hd, List.filter_cons]
        cases hc : c.now <;> simp [List.count_cons, Nat.add_comm]
      have hother : ∀ j, j ≠ i → liveFrom (runs j) (seen j) =
          liveFrom (runs j) (seen' j) := by
        intro j hj; simp [seen', hj]
      have hsum : ∀ (a : Nat) (n : Nat) (f g : Nat → Nat), i < n →
          f i = a + g i → (∀ j, j ≠ i → f j = g j) →
          ((List.range n).map f).sum = a + ((List.range n).map g).sum := by
        intro a n f g hin hfi hfg
        induction n with
        | zero => omega
        | succ n ihn =>
          rw [List.range_succ]
          simp only [List.map_append, List.sum_append, List.map_cons,
            List.map_nil, List.sum_cons, List.sum_nil]
          by_cases hn : i = n
          · subst hn
            have : (List.range i).map f = (List.range i).map g := by
              apply List.map_congr_left
              intro j hj
              exact hfg j (by have := List.mem_range.mp hj; omega)
            rw [this, hfi]; omega
          · rw [ihn (by omega), hfg n (fun e => hn e.symm)]; omega
      rw [hsum _ m _ (fun j => (liveFrom (runs j) (seen' j)).count key) him
        hterm (fun j hj => by rw [hother j hj]), ← hrec]
      simp only [carried]
      cases hc : c.now
      · have : ¬ seen i ∈ late (runs i) 0 := by rw [hlate, hc]; simp
        simp only [this, ite_false, List.count_cons, hk]
        by_cases hkey : c.key = key <;> simp [hkey, seen', Nat.add_comm]
      · have : seen i ∈ late (runs i) 0 := by rw [hlate, hc]
        simp [this, seen']

/-- A coin that was spent before the merge still is. -/
def Grows (r : List (Coin κ)) : Prop := ∀ c ∈ r, c.before = true → c.now = true

theorem liveFrom_zero (r : List (Coin κ)) (h : Grows r) :
    liveFrom r 0 = live r := by
  simp only [liveFrom, List.drop_zero, live, taken, List.filter_filter]
  congr 1
  apply List.filter_congr
  intro c hc
  have := h c hc
  cases hb : c.before <;> cases hn : c.now <;> simp_all

/-- A merge changes nothing: after `carry`, the new run has the same unspent coins
as its inputs together, however these were interleaved and whatever was spent
while the merge ran. So any runs can be merged, at any time, in any order. -/
theorem merge_keeps_coins [DecidableEq κ] (runs : Nat → List (Coin κ)) (m : Nat)
    (out : Output κ) (h : Merges runs out) (hg : ∀ i, Grows (runs i))
    (hm : ∀ p ∈ out, p.1 < m) (key : κ) :
    (carried runs out fun _ => 0).count key =
      ((List.range m).map fun i => (live (runs i)).count key).sum := by
  rw [carried_filter runs out (fun _ => 0) (by simpa [Merges] using h) key m hm]
  congr 1
  apply List.map_congr_left
  intro i _
  rw [liveFrom_zero _ (hg i)]

end CoinStore
