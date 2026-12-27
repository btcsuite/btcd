/-!
# Runs of blocks

`blockchain/indexstore` keeps an index of consecutive blocks in a run. Here, a run is
what it says: for every question, the list of the transactions that match, each with
its slot. A question is a predicate on transactions, such as "involves this address"
or "has this hash of an ID".

Slots count from the start of the run. A block takes a multiple of 16 slots, so that
the place of a group of transactions is known from the slot alone.
-/

namespace IndexStore

variable {τ : Type}

/-- The number of slots that a block takes. -/
def width (b : List τ) : Nat := (b.length + 15) / 16 * 16

theorem length_le_width (b : List τ) : b.length ≤ width b := by
  unfold width; omega

/-- The number of slots of some blocks. -/
def size : List (List τ) → Nat
  | [] => 0
  | b :: bs => width b + size bs

/-- The matches in a block whose first slot is `s`. -/
def findIn (p : τ → Bool) : List τ → Nat → List (Nat × τ)
  | [], _ => []
  | t :: b, s => if p t then (s, t) :: findIn p b (s + 1) else findIn p b (s + 1)

/-- The matches in some blocks whose first slot is `s`. The run that is made from
these blocks says `find p bs 0`. -/
def find (p : τ → Bool) : List (List τ) → Nat → List (Nat × τ)
  | [], _ => []
  | b :: bs, s => findIn p b s ++ find p bs (s + width b)

/-- What a merge does to the entries of a run behind `k` other slots. -/
def shift (k : Nat) (l : List (Nat × τ)) : List (Nat × τ) :=
  l.map fun e => (e.1 + k, e.2)

theorem findIn_shift (p : τ → Bool) (b : List τ) (s k : Nat) :
    findIn p b (s + k) = shift k (findIn p b s) := by
  induction b generalizing s with
  | nil => rfl
  | cons t b ih =>
    have h : s + k + 1 = s + 1 + k := by omega
    simp only [findIn, h, ih]
    split <;> simp [shift]

theorem find_shift (p : τ → Bool) (bs : List (List τ)) (s k : Nat) :
    find p bs (s + k) = shift k (find p bs s) := by
  induction bs generalizing s with
  | nil => rfl
  | cons b bs ih =>
    have h : s + k + width b = s + width b + k := by omega
    simp only [find, h, ih, findIn_shift]
    simp [shift]

theorem size_append (xs ys : List (List τ)) :
    size (xs ++ ys) = size xs + size ys := by
  induction xs with
  | nil => simp [size]
  | cons b xs ih => simp [size, ih]; omega

theorem find_append (p : τ → Bool) (xs ys : List (List τ)) (s : Nat) :
    find p (xs ++ ys) s = find p xs s ++ find p ys (s + size xs) := by
  induction xs generalizing s with
  | nil => simp [find, size]
  | cons b xs ih =>
    have h : s + (width b + size xs) = s + width b + size xs := by omega
    simp [find, size, ih, h]

/-- **Merging.** Two neighbors, of which the second is shifted by the slots of the
first, are the run that would have been made from all of their blocks. -/
theorem merge (p : τ → Bool) (xs ys : List (List τ)) :
    find p xs 0 ++ shift (size xs) (find p ys 0) = find p (xs ++ ys) 0 := by
  rw [find_append, ← find_shift]

/-- Any order of merges that keeps neighbors together. -/
inductive Tree (τ : Type) where
  | leaf (bs : List (List τ))
  | node (l r : Tree τ)

def Tree.blocks : Tree τ → List (List τ)
  | leaf bs => bs
  | node l r => l.blocks ++ r.blocks

def Tree.eval (p : τ → Bool) : Tree τ → List (Nat × τ)
  | leaf bs => find p bs 0
  | node l r => l.eval p ++ shift (size l.blocks) (r.eval p)

/-- **Any merges.** The outcome depends only on the blocks, not on how they were
split into runs, nor on the order of the merges. So runs can be made from blocks that
arrive in any order. -/
theorem any_merges (p : τ → Bool) (t : Tree τ) :
    t.eval p = find p t.blocks 0 := by
  induction t with
  | leaf bs => rfl
  | node l r hl hr => simp only [Tree.eval, Tree.blocks, hl, hr, merge]

theorem findIn_bounds (p : τ → Bool) (b : List τ) (s : Nat) :
    ∀ e ∈ findIn p b s, s ≤ e.1 ∧ e.1 < s + b.length := by
  induction b generalizing s with
  | nil => simp [findIn]
  | cons t b ih =>
    intro e he
    simp only [findIn] at he
    split at he
    · rcases List.mem_cons.mp he with h | h
      · subst h; simp
      · have := ih (s + 1) e h; simp; omega
    · have := ih (s + 1) e he; simp; omega

theorem find_bounds (p : τ → Bool) (bs : List (List τ)) (s : Nat) :
    ∀ e ∈ find p bs s, s ≤ e.1 ∧ e.1 < s + size bs := by
  induction bs generalizing s with
  | nil => simp [find]
  | cons b bs ih =>
    intro e he
    simp only [find, List.mem_append] at he
    simp only [size]
    rcases he with h | h
    · have := findIn_bounds p b s e h
      have := length_le_width b
      omega
    · have := ih _ e h; omega

/-- The entries of a run that count, if only those below slot `k` do. -/
def below (k : Nat) (l : List (Nat × τ)) : List (Nat × τ) :=
  l.filter fun e => decide (e.1 < k)

/-- **Reorganizations.** To ignore the entries from the first removed block on is
the same as to have a run without those blocks. The removed blocks themselves aren't
needed for that. -/
theorem cut (p : τ → Bool) (bs : List (List τ)) (n : Nat) :
    below (size (bs.take n)) (find p bs 0) = find p (bs.take n) 0 := by
  have h : find p bs 0 =
      find p (bs.take n) 0 ++ find p (bs.drop n) (size (bs.take n)) := by
    have := find_append p (bs.take n) (bs.drop n) 0
    rwa [List.take_append_drop, Nat.zero_add] at this
  rw [h]
  unfold below
  rw [List.filter_append]
  have h1 : (find p (bs.take n) 0).filter
      (fun e => decide (e.1 < size (bs.take n))) = find p (bs.take n) 0 := by
    apply List.filter_eq_self.mpr
    intro e he
    have := find_bounds p _ _ e he
    simp; omega
  have h2 : (find p (bs.drop n) (size (bs.take n))).filter
      (fun e => decide (e.1 < size (bs.take n))) = [] := by
    apply List.filter_eq_nil_iff.mpr
    intro e he
    have := find_bounds p _ _ e he
    simp; omega
  rw [h1, h2, List.append_nil]

/-- **A reorganization during a merge.** The merge has read `xs` and `ys` as they were
when it began. If `n` of their blocks are left when it ends, its output is cut there,
and is the same as if the merge had begun after the reorganization. -/
theorem cut_merge (p : τ → Bool) (xs ys : List (List τ)) (n : Nat) :
    below (size ((xs ++ ys).take n))
      (find p xs 0 ++ shift (size xs) (find p ys 0)) =
    find p ((xs ++ ys).take n) 0 := by
  rw [merge, cut]

/-- The slots of a list grow, so those that count are its beginning. -/
theorem sorted (p : τ → Bool) (bs : List (List τ)) (s : Nat) :
    (find p bs s).Pairwise fun a b => a.1 < b.1 := by
  have hin : ∀ (b : List τ) (s : Nat),
      (findIn p b s).Pairwise fun a b => a.1 < b.1 := by
    intro b
    induction b with
    | nil => intro s; simp [findIn]
    | cons t b ih =>
      intro s
      simp only [findIn]
      split
      · refine List.pairwise_cons.mpr ⟨?_, ih _⟩
        intro e he
        have := findIn_bounds p b (s + 1) e he
        simp; omega
      · exact ih _
  induction bs generalizing s with
  | nil => simp [find]
  | cons b bs ih =>
    simp only [find]
    refine List.pairwise_append.mpr ⟨hin b s, ih _, ?_⟩
    intro x hx y hy
    have := findIn_bounds p b s x hx
    have := find_bounds p bs _ y hy
    have := length_le_width b
    omega

/-- **Fingerprints.** The run has a hash of the ID, and the reader compares the IDs of
what it finds. Whatever the hash function is, and however often hashes are equal, the
reader ends up with exactly the transactions that have the ID. -/
theorem verified {ι κ : Type} [DecidableEq ι] [DecidableEq κ] (id : τ → ι)
    (hash : ι → κ) (x : ι) (bs : List (List τ)) (s : Nat) :
    (find (fun t => decide (hash (id t) = hash x)) bs s).filter
      (fun e => decide (id e.2 = x)) =
    find (fun t => decide (id t = x)) bs s := by
  have hin : ∀ (b : List τ) (s : Nat),
      (findIn (fun t => decide (hash (id t) = hash x)) b s).filter
        (fun e => decide (id e.2 = x)) =
      findIn (fun t => decide (id t = x)) b s := by
    intro b
    induction b with
    | nil => intro s; rfl
    | cons t b ih =>
      intro s
      by_cases h : id t = x
      · simp [findIn, h, ih]
      · by_cases h' : hash (id t) = hash x <;> simp [findIn, h, h', ih]
  induction bs generalizing s with
  | nil => rfl
  | cons b bs ih => simp only [find, List.filter_append, hin, ih]

/-- What `Snapshot.AddrTxs` does with the lists of an address in the runs: it leaves
out whole lists while it can, and takes what it needs from the others. -/
def page {β : Type} : List (List β) → Nat → Nat → List β
  | [], _, _ => []
  | l :: ls, skip, count =>
    if l.length ≤ skip then page ls (skip - l.length) count
    else
      let got := (l.drop skip).take count
      if got.length = count then got else got ++ page ls 0 (count - got.length)

/-- **Pages.** That is a page of all lists together. -/
theorem page_eq {β : Type} (ls : List (List β)) (skip count : Nat) :
    page ls skip count = (ls.flatten.drop skip).take count := by
  induction ls generalizing skip count with
  | nil => simp [page]
  | cons l ls ih =>
    simp only [page, List.flatten_cons]
    split
    · rename_i h
      rw [ih, List.drop_append, List.drop_eq_nil_of_le h, List.nil_append]
    · rename_i h
      have h0 : skip - l.length = 0 := by omega
      rw [List.drop_append, h0, List.drop_zero, List.take_append]
      split
      · rename_i hc
        have : count - (l.drop skip).length = 0 := by
          simp only [List.length_take] at hc; omega
        rw [this, List.take_zero, List.append_nil]
      · rename_i hc
        have : count - ((l.drop skip).take count).length =
            count - (l.drop skip).length := by
          simp only [List.length_take] at hc ⊢; omega
        rw [ih, List.drop_zero, this]

/-- Newest first: the same for the runs and their lists in the other direction. -/
theorem page_reverse {β : Type} (ls : List (List β)) (skip count : Nat) :
    page (ls.reverse.map List.reverse) skip count =
      (ls.flatten.reverse.drop skip).take count := by
  rw [page_eq, List.reverse_flatten, List.map_reverse]

end IndexStore
