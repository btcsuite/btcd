/-!
# The list of the newest blocks

`spine` in `blockchain/coinstore/window.go` is the skew-binary list of Okasaki. A
tree of size `2^(k+1) - 1` is a block with two trees of size `2^k - 1` before it.
The hash table that goes with each tree is left out, since it only makes a lookup
in the tree's blocks faster.
-/

namespace CoinStore

variable {β : Type}

inductive Tree (β : Type) where
  | leaf (b : β)
  | node (b : β) (newer older : Tree β)

/-- The number of blocks, as the Go code keeps it. -/
def Tree.size : Tree β → Nat
  | .leaf _ => 1
  | .node _ n o => n.size + o.size + 1

def Tree.blocks : Tree β → List β
  | .leaf b => [b]
  | .node b n o => b :: (n.blocks ++ o.blocks)

abbrev Spine (β : Type) := List (Tree β)

/-- All blocks, newest first. -/
def blocks (s : Spine β) : List β := s.flatMap Tree.blocks

def push (b : β) : Spine β → Spine β
  | t :: u :: s =>
    if t.size = u.size then .node b t u :: s else .leaf b :: t :: u :: s
  | s => .leaf b :: s

def pop : Spine β → Spine β
  | [] => []
  | .leaf _ :: s => s
  | .node _ n o :: s => n :: o :: s

/-- Adding a block puts it in front of the others. -/
theorem blocks_push (b : β) (s : Spine β) : blocks (push b s) = b :: blocks s := by
  unfold push
  split
  · split <;> simp [blocks, Tree.blocks]
  · simp [blocks, Tree.blocks]

/-- Removing the newest block leaves the others. -/
theorem blocks_pop (s : Spine β) : blocks (pop s) = (blocks s).tail := by
  match s with
  | [] => rfl
  | .leaf _ :: _ => simp [pop, blocks, Tree.blocks]
  | .node _ _ _ :: _ => simp [pop, blocks, Tree.blocks]

/-- A tree with `k` levels. -/
inductive Perfect : Nat → Tree β → Prop
  | leaf (b : β) : Perfect 0 (.leaf b)
  | node (b : β) (n o : Tree β) (k : Nat) :
    Perfect k n → Perfect k o → Perfect (k + 1) (.node b n o)

theorem Perfect.size {k : Nat} {t : Tree β} (h : Perfect k t) :
    t.size + 1 = 2 ^ (k + 1) := by
  induction h with
  | leaf => rfl
  | node b n o k _ _ hn ho => simp only [Tree.size, Nat.pow_succ] at *; omega

/-- The levels of the trees grow strictly, but the first two may be equal. -/
inductive Skew : Spine β → List Nat → Prop
  | nil : Skew [] []
  | cons (t : Tree β) (k : Nat) (s : Spine β) (ks : List Nat) :
    Perfect k t → Skew s ks → ks.Pairwise (· < ·) →
    (∀ j ∈ ks, k ≤ j) → Skew (t :: s) (k :: ks)

theorem pow_inj {a b : Nat} (h : 2 ^ (a + 1) = 2 ^ (b + 1)) : a = b := by
  rcases Nat.lt_trichotomy a b with hl | he | hl
  · have := Nat.pow_lt_pow_right (a := 2) (by omega) (Nat.succ_lt_succ hl)
    simp only [Nat.succ_eq_add_one] at this
    omega
  · exact he
  · have := Nat.pow_lt_pow_right (a := 2) (by omega) (Nat.succ_lt_succ hl)
    simp only [Nat.succ_eq_add_one] at this
    omega

/-- Adding a block keeps the shape, so a list of `n` blocks has at most about
`log n` trees, and a lookup needs as many probes. -/
theorem skew_push (b : β) (s : Spine β) (ks : List Nat) (h : Skew s ks) :
    ∃ ks', Skew (push b s) ks' := by
  cases h with
  | nil => exact ⟨[0], .cons _ _ _ _ (.leaf b) .nil .nil (by simp)⟩
  | cons t k s ks ht hs hp hk =>
    cases hs with
    | nil =>
      exact ⟨[0, k], .cons _ _ _ _ (.leaf b) (.cons _ _ _ _ ht .nil .nil (by simp))
        (by simp) (by simp)⟩
    | cons u j s js hu hs hp' hj =>
      have h1 := ht.size
      have h2 := hu.size
      have hfirst := (List.pairwise_cons.mp hp).1
      by_cases he : t.size = u.size
      · have hkj : k = j := pow_inj (by rw [← h1, ← h2, he])
        subst hkj
        simp only [push, ite_eq_left he]
        exact ⟨(k + 1) :: js,
          .cons _ _ _ _ (.node b t u k ht hu) hs hp' fun i hi => hfirst i hi⟩
      · have hkj : k ≠ j := by
          intro e
          subst e
          exact he (by omega)
        have hlt : k < j := by
          have := hk j (by simp)
          omega
        have hks : (k :: j :: js).Pairwise (· < ·) := by
          refine List.pairwise_cons.mpr ⟨?_, hp⟩
          intro i hi
          rcases List.mem_cons.mp hi with e | hi
          · omega
          · have := hfirst i hi; omega
        simp only [push, ite_eq_right he]
        exact ⟨0 :: k :: j :: js, .cons _ _ _ _ (.leaf b)
          (.cons _ _ _ _ ht (.cons _ _ _ _ hu hs hp' hj) hp hk) hks
          (by simp)⟩

/-! ## Lookups -/

/-- The newest event about an outpoint, in the blocks of a list. An event is what a
block says about it, if anything. -/
def newest {ε : Type} (f : β → Option ε) (l : List β) : Option ε := l.findSome? f

/-- Looking at one tree after another finds the newest event of the whole list. -/
theorem lookup {ε : Type} (f : β → Option ε) (s : Spine β) :
    s.findSome? (fun t => newest f t.blocks) = newest f (blocks s) := by
  induction s with
  | nil => rfl
  | cons t s ih =>
    have hb : blocks (t :: s) = t.blocks ++ blocks s := by simp [blocks]
    rw [List.findSome?_cons, ih, hb]
    simp only [newest, List.findSome?_append]
    cases List.findSome? f t.blocks <;> simp

end CoinStore
