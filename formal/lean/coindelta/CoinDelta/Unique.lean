import CoinDelta.Early

/-!
# Transactions with the same ID

`sound` needs a chain that creates no outpoint twice. The Go code only checks
that no two coinbases have the same ID. This file proves that this is enough,
given that the merges succeed. It also covers the two blocks of mainnet that
have overwritten an earlier coinbase.
-/

namespace CoinDelta

/-! ## Accepted merges never overdraw -/

/-- How often a chain spends the outpoint. -/
def spends : List Op → Nat
  | [] => 0
  | .create _ :: ops => spends ops
  | .spend _ :: ops => spends ops + 1

theorem spends_append (xs ys : List Op) :
    spends (xs ++ ys) = spends xs + spends ys := by
  induction xs with
  | nil => simp [spends]
  | cons op ops ih => cases op <;> simp [spends, ih] <;> omega

/-- The number of entries, zero or one. -/
def size : Option Nat → Nat
  | none => 0
  | some _ => 1

/-- A merge removes as many creates as spends, and never a spend of the left
side. -/
theorem mul_size {a b g : Entry} {m : List Match}
    (h : a.mul b = .ok (g, m)) :
    size g.spend + size a.create + size b.create =
        size g.create + size a.spend + size b.spend ∧
      size a.spend ≤ size g.spend ∧
      size a.spend + size b.spend ≤ size g.spend + size a.create := by
  obtain ⟨as, ac⟩ := a
  obtain ⟨bs, bc⟩ := b
  cases as <;> cases ac <;> cases bs <;> cases bc <;>
    simp_all [Entry.mul] <;> (obtain ⟨rfl, _⟩ := h; simp [size])

/-- A delta keeps the difference between creates and spends. -/
theorem balance {t : Tree} {g : Entry} {ms : List Match}
    (h : Entry.eval t = .ok (g, ms)) :
    size g.spend + creates t.ops = size g.create + spends t.ops := by
  induction t generalizing g ms with
  | empty =>
    simp only [Entry.eval, Except.ok.injEq, Prod.mk.injEq] at h
    obtain ⟨rfl, _⟩ := h
    simp [Tree.ops, creates, spends, size]
  | leaf op =>
    cases op <;> simp only [Entry.eval, Entry.ofOp, Except.ok.injEq,
      Prod.mk.injEq] at h <;> obtain ⟨rfl, _⟩ := h <;>
      simp [Tree.ops, creates, spends, size]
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
          have h1 := ihl hl
          have h2 := ihr hr
          have h3 := mul_size hm
          simp only [Tree.ops, creates_append, spends_append]
          omega

/-- **No prefix of an accepted chain spends an outpoint more often than it
creates it**, apart from the spend that is left. This needs no assumption about
how often the outpoint is created. -/
theorem no_overdraft {t : Tree} {g : Entry} {ms : List Match}
    (h : Entry.eval t = .ok (g, ms)) (pre post : List Op)
    (hp : t.ops = pre ++ post) :
    spends pre ≤ creates pre + size g.spend := by
  induction t generalizing g ms pre post with
  | empty =>
    simp only [Tree.ops] at hp
    obtain ⟨rfl, _⟩ := List.append_eq_nil_iff.mp hp.symm
    simp [spends]
  | leaf op =>
    simp only [Entry.eval, Except.ok.injEq, Prod.mk.injEq] at h
    obtain ⟨rfl, _⟩ := h
    simp only [Tree.ops] at hp
    cases pre with
    | nil => simp [spends]
    | cons x xs =>
      simp only [List.cons_append, List.cons.injEq] at hp
      obtain ⟨rfl, hp⟩ := hp
      obtain ⟨rfl, _⟩ := List.append_eq_nil_iff.mp hp.symm
      cases op <;> simp [spends, creates, Entry.ofOp, size]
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
          have hs := mul_size hm
          have hb := balance hl
          simp only [Tree.ops] at hp
          rcases List.append_eq_append_iff.mp hp with
            ⟨q, rfl, hq⟩ | ⟨q, hq, _⟩
          · have := ihr hr q post hq
            simp only [creates_append, spends_append]
            omega
          · have := ihl hl pre q hq
            omega

/-! ## Distinct coinbases make all transactions distinct -/

/-- A transaction, as far as its ID and its coins matter. A coinbase has no
inputs. `outs` says which outputs can be spent. -/
structure Tx where
  id : Nat
  ins : List (Nat × Nat)
  outs : Nat → Bool

/-- What a transaction does to the outpoint `o`. The names of coins and spenders
don't matter here. -/
def Tx.ops (o : Nat × Nat) (x : Tx) : List Op :=
  (x.ins.filter (· = o)).map (fun _ => .spend 0) ++
    if x.id = o.1 ∧ x.outs o.2 then [.create 0] else []

/-- What a chain does to the outpoint `o`. -/
def chainOps (o : Nat × Nat) (xs : List Tx) : List Op := xs.flatMap (Tx.ops o)

theorem creates_spends_only (n : List (Nat × Nat)) :
    creates (n.map fun _ => Op.spend 0) = 0 := by
  induction n <;> simp_all [creates]

theorem spends_length (n : List (Nat × Nat)) :
    spends (n.map fun _ => Op.spend 0) = n.length := by
  induction n <;> simp_all [spends]

theorem spends_pos {o : Nat × Nat} {ins : List (Nat × Nat)} (h : o ∈ ins) :
    1 ≤ spends ((ins.filter (· = o)).map fun _ => Op.spend 0) := by
  rw [spends_length]
  exact List.length_pos_of_mem (List.mem_filter.mpr ⟨h, by simp⟩)

theorem spends_mem {o : Nat × Nat} {xs : List Tx} {x : Tx} (hx : x ∈ xs)
    (h : o ∈ x.ins) : 1 ≤ spends (chainOps o xs) := by
  induction xs with
  | nil => simp at hx
  | cons y ys ih =>
    simp only [chainOps, List.flatMap_cons, spends_append]
    rcases List.mem_cons.mp hx with rfl | hx
    · have := spends_pos h
      simp only [Tx.ops, spends_append]
      omega
    · have := ih hx
      simp only [chainOps] at this
      omega

theorem creates_none {o : Nat × Nat} {xs : List Tx}
    (h : ∀ x ∈ xs, x.id ≠ o.1) : creates (chainOps o xs) = 0 := by
  induction xs with
  | nil => rfl
  | cons y ys ih =>
    simp only [chainOps, List.flatMap_cons, creates_append]
    have h1 := ih fun x hx => h x (List.mem_cons_of_mem _ hx)
    have h2 := h y List.mem_cons_self
    simp only [chainOps] at h1
    simp [Tx.ops, creates_spends_only, h1, h2]

/-- Transactions with distinct IDs create each outpoint at most once. -/
theorem creates_once {o : Nat × Nat} {xs : List Tx}
    (h : xs.Pairwise (·.id ≠ ·.id)) : creates (chainOps o xs) ≤ 1 := by
  induction xs with
  | nil => simp [chainOps, creates]
  | cons y ys ih =>
    obtain ⟨hy, hys⟩ := List.pairwise_cons.mp h
    simp only [chainOps, List.flatMap_cons, creates_append]
    by_cases hid : y.id = o.1
    · have h1 : creates (chainOps o ys) = 0 :=
        creates_none fun x hx he => hy x hx (hid.trans he.symm)
      simp only [chainOps] at h1
      simp only [Tx.ops, creates_append, creates_spends_only, h1]
      split <;> simp [creates]
    · have h1 := ih hys
      simp only [chainOps] at h1
      simp [Tx.ops, creates_spends_only, hid, h1]

/-- **Distinct coinbases are enough.** Take a chain in which transactions with
the same ID have the same inputs, and coinbases with the same ID don't occur. If
the merges succeed for each outpoint and leave no spend, no two transactions
have the same ID.

Coinbases that `Build` skips are not part of `xs`, since they do nothing. -/
theorem ids_unique (xs : List Tx)
    (hid : ∀ x ∈ xs, ∀ y ∈ xs, x.id = y.id → x.ins = y.ins)
    (hcb : xs.Pairwise fun x y => x.ins = [] → y.ins = [] → x.id ≠ y.id)
    (hd : ∀ o, ∃ t st ms, t.ops = chainOps o xs ∧
      Entry.eval t = .ok (⟨none, st⟩, ms)) :
    xs.Pairwise (·.id ≠ ·.id) := by
  suffices h : ∀ pre post, xs = pre ++ post → pre.Pairwise (·.id ≠ ·.id) from
    h xs [] (by simp)
  intro pre
  induction hn : pre.length generalizing pre with
  | zero => intro _ _; simp [List.length_eq_zero_iff.mp hn]
  | succ n ih =>
    intro post hx
    obtain ⟨init, y, rfl⟩ : ∃ init y, pre = init ++ [y] :=
      ⟨_, _, (List.dropLast_concat_getLast
        (by intro h; simp [h] at hn : pre ≠ [])).symm⟩
    have hinit := ih init (by simpa using hn) ([y] ++ post) (by simp [hx])
    refine List.pairwise_append.mpr ⟨hinit, by simp, ?_⟩
    intro x hxi z hz he
    obtain rfl := List.mem_singleton.mp hz
    have hins := hid x (by simp [hx, hxi]) z (by simp [hx]) he
    cases hc : z.ins with
    | nil =>
      rw [hx] at hcb
      have h1 := (List.pairwise_append.mp hcb).1
      have h2 := (List.pairwise_append.mp h1).2.2 x hxi z (by simp)
      exact h2 (hins.trans hc) hc he
    | cons o os =>
      -- Both spend `o`, which only one transaction before `z` can create.
      have ho : o ∈ z.ins := by simp [hc]
      obtain ⟨t, st, ms, ht, hev⟩ := hd o
      have hsplit : t.ops =
          (chainOps o init ++
            (z.ins.filter (· = o)).map fun _ => Op.spend 0) ++
          ((if z.id = o.1 ∧ z.outs o.2 then [Op.create 0] else []) ++
            chainOps o post) := by
        rw [ht, hx]; simp [chainOps, Tx.ops]
      have h1 := no_overdraft hev _ _ hsplit
      have h2 := spends_mem hxi (hins ▸ ho)
      have h3 := spends_pos ho
      have h4 := creates_once (o := o) hinit
      simp only [spends_append, creates_append, creates_spends_only,
        size] at h1
      omega

/-- What `deltasync.Pipeline` relies on: with distinct coinbases, a chain whose
merges succeed and leave no spend is valid for every outpoint. -/
theorem accepted_valid (xs : List Tx)
    (hid : ∀ x ∈ xs, ∀ y ∈ xs, x.id = y.id → x.ins = y.ins)
    (hcb : xs.Pairwise fun x y => x.ins = [] → y.ins = [] → x.id ≠ y.id)
    (hd : ∀ o, ∃ t st ms, t.ops = chainOps o xs ∧
      Entry.eval t = .ok (⟨none, st⟩, ms)) (o : Nat × Nat) :
    ∃ st ms, run (chainOps o xs) none = some (st, ms) := by
  obtain ⟨t, st, ms, ht, hev⟩ := hd o
  refine ⟨st, ms, ht ▸ sound ?_ hev⟩
  rw [ht]
  exact creates_once (ids_unique xs hid hcb hd)

/-! ## The check of the coinbases -/

/-- **`coinBases.check` finds every repeated coinbase.** `cb` gives the coinbase
of each height, and `claim` the height that it starts with, if any. From `bip34`
on that is the height of its block. It is enough to compare the earlier ones
with each other, and with the block that they claim to be. -/
theorem check_unique {T : Type} (cb : Nat → T) (claim : T → Option Nat)
    (bip34 tip : Nat)
    (hlate : ∀ h, bip34 ≤ h → h ≤ tip → claim (cb h) = some h)
    (hearly : ∀ i j, i < j → j < bip34 → j ≤ tip → cb i ≠ cb j)
    (hclaim : ∀ i h, i < bip34 → i ≤ tip → claim (cb i) = some h →
      bip34 ≤ h → h ≤ tip → cb h ≠ cb i)
    (i j : Nat) (hij : i < j) (hj : j ≤ tip) : cb i ≠ cb j := by
  intro he
  by_cases h1 : j < bip34
  · exact hearly i j hij h1 hj he
  · have hcj := hlate j (by omega) hj
    by_cases h2 : i < bip34
    · exact hclaim i j h2 (by omega) (he ▸ hcj) (by omega) hj he.symm
    · have hci := hlate i (by omega) (by omega)
      rw [he, hcj] at hci
      simp only [Option.some.injEq] at hci
      omega

/-! ## Overwritten coinbases -/

/-- Sequential validation of a chain in which a create may replace an unspent
coin, as it did twice on mainnet. -/
def runOver (first again : Nat) (mid rest : List Op) :
    Option (Option Nat × List Match) :=
  match run (.create first :: mid) none with
  | none => none
  | some (_, ms) =>
    match run rest (some again) with
    | none => none
    | some (st, ms') => some (st, ms ++ ms')

/-- **The first coinbase can be left out** if nothing has touched it before it
was overwritten. -/
theorem skip_overwritten (first again : Nat) (rest : List Op) :
    runOver first again [] rest = run (.create again :: rest) none := by
  simp only [runOver, run, step, List.nil_append]
  cases run rest (some again) <;> rfl

/-- It can't be left out if it was spent in between. This is why the Go code
decides by the hash of the second block, which commits to all blocks between the
two. -/
theorem skip_needs_unspent :
    runOver 1 2 [.spend 1] [] = some (some 2, [(1, 1)]) ∧
      run [.spend 1, .create 2] none = none :=
  ⟨rfl, rfl⟩

end CoinDelta
