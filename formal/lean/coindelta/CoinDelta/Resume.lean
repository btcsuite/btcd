import CoinDelta.Theorems

/-!
# Going on after a crash

A checkpoint saves some deltas, and the matches that were found so far. The next
run starts from these deltas and builds the rest of the chain anew. It may merge
in another order than the first run. The matches that went into a saved delta
can't be found again, because the delta doesn't hold them any more.
-/

namespace CoinDelta

/-- The merges of a run that starts from saved deltas. -/
inductive Resumed where
  /-- A range of blocks that no saved delta covers. -/
  | rest (t : Tree)
  /-- A saved delta, with the merges that the earlier run made it from. -/
  | saved (t : Tree)
  | node (l r : Resumed)

/-- The same merges without a crash. -/
def Resumed.whole : Resumed → Tree
  | .rest t => t
  | .saved t => t
  | .node l r => .node l.whole r.whole

/-- What the later run computes. A saved delta reports no matches. -/
def Resumed.eval : Resumed → Except Err (Entry × List Match)
  | .rest t => Entry.eval t
  | .saved t =>
    match Entry.eval t with
    | .error e => .error e
    | .ok (g, _) => .ok (g, [])
  | .node l r =>
    match l.eval with
    | .error e => .error e
    | .ok (a, la) =>
      match r.eval with
      | .error e => .error e
      | .ok (b, lb) =>
        match a.mul b with
        | .error e => .error e
        | .ok (g, m) => .ok (g, la ++ m ++ lb)

/-- The matches within the saved deltas, which only the logs still have. -/
def Resumed.kept : Resumed → List Match
  | .rest _ => []
  | .saved t =>
    match Entry.eval t with
    | .error _ => []
    | .ok (_, ms) => ms
  | .node l r => l.kept ++ r.kept

/-- Starting from saved deltas gives the same delta. The matches in the logs and
those that the later run reports are together those of a run without a crash,
each of them once. -/
theorem resume_eval (t : Resumed) :
    match t.eval with
    | .error e => Entry.eval t.whole = .error e
    | .ok (g, new) =>
      ∃ ms, Entry.eval t.whole = .ok (g, ms) ∧ ms.Perm (t.kept ++ new) := by
  induction t with
  | rest t =>
    simp only [Resumed.eval, Resumed.whole, Resumed.kept]
    cases h : Entry.eval t with
    | error e => simp
    | ok x => exact ⟨x.2, rfl, by simp⟩
  | saved t =>
    simp only [Resumed.eval, Resumed.whole, Resumed.kept]
    cases h : Entry.eval t with
    | error e => simp
    | ok x => exact ⟨x.2, rfl, by simp⟩
  | node l r ihl ihr =>
    simp only [Resumed.eval, Resumed.whole, Resumed.kept, Entry.eval]
    cases hl : l.eval with
    | error e => simp only [hl] at ihl; simp [ihl]
    | ok x =>
      obtain ⟨a, la⟩ := x
      simp only [hl] at ihl
      obtain ⟨ma, ha, pa⟩ := ihl
      simp only [ha]
      cases hr : r.eval with
      | error e => simp only [hr] at ihr; simp [ihr]
      | ok y =>
        obtain ⟨b, lb⟩ := y
        simp only [hr] at ihr
        obtain ⟨mb, hb, pb⟩ := ihr
        simp only [hb]
        cases hm : a.mul b with
        | error e => simp
        | ok z =>
          obtain ⟨g, m⟩ := z
          refine ⟨ma ++ m ++ mb, rfl, ?_⟩
          rw [List.perm_iff_count] at *
          intro x
          simp only [List.count_append, pa x, pb x]
          omega

/-- **A crash changes nothing.** For a chain that creates the outpoint at most
once, the later run succeeds and leaves no spend exactly if the chain is valid,
and then it has the same coin, and the same matches together with the logs. -/
theorem resume_decides (t : Resumed) (st : Option Nat)
    (hc : creates t.whole.ops ≤ 1) :
    (∃ new, t.eval = .ok (⟨none, st⟩, new)) ↔
      ∃ ms, run t.whole.ops none = some (st, ms) := by
  have h := resume_eval t
  constructor
  · rintro ⟨new, hn⟩
    simp only [hn] at h
    obtain ⟨ms, he, _⟩ := h
    exact ⟨ms, sound hc he⟩
  · rintro ⟨ms, hr⟩
    have he := complete hr
    cases hn : t.eval with
    | error e => simp only [hn] at h; simp [he] at h
    | ok x =>
      obtain ⟨g, new⟩ := x
      simp only [hn] at h
      obtain ⟨ms', he', _⟩ := h
      rw [he] at he'
      simp only [Except.ok.injEq, Prod.mk.injEq] at he'
      exact ⟨new, by rw [he'.1]⟩

theorem resume_matches {t : Resumed} {st : Option Nat} {ms new : List Match}
    {g : Entry} (hr : run t.whole.ops none = some (st, ms))
    (hn : t.eval = .ok (g, new)) : ms.Perm (t.kept ++ new) := by
  have h := resume_eval t
  simp only [hn] at h
  obtain ⟨ms', he, hp⟩ := h
  rw [complete hr] at he
  simp only [Except.ok.injEq, Prod.mk.injEq] at he
  exact he.2 ▸ hp

/-- The range of `u` is one that the merges of `t` went through. -/
inductive Tree.Within : Tree → Tree → Prop where
  | refl (t : Tree) : Within t t
  | left {u l r : Tree} : Within u l → Within u (.node l r)
  | right {u l r : Tree} : Within u r → Within u (.node l r)

/-- **A stale match is a copy.** The logs may also hold matches from merges whose
result was lost, in any order of merging. On a valid chain each of them is among
the matches that count, so leaving out copies is enough. -/
theorem stale {t : Resumed} {earlier u : Tree} {st : Option Nat}
    {ms new lost : List Match} {g g' : Entry} {m : Match}
    (hr : run t.whole.ops none = some (st, ms))
    (hn : t.eval = .ok (g, new))
    (hsame : earlier.ops = t.whole.ops) (hu : u.Within earlier)
    (hl : Entry.eval u = .ok (g', lost)) (hm : m ∈ lost) :
    m ∈ t.kept ++ new := by
  rw [← (resume_matches hr hn).mem_iff]
  rw [← hsame] at hr
  have he := complete hr
  clear hr hsame hn
  generalize Entry.mk none st = e at he
  induction hu generalizing e ms with
  | refl => simp_all
  | @left l r _ ih | @right l r _ ih =>
    simp only [Entry.eval] at he
    cases h1 : Entry.eval l with
    | error e => simp [h1] at he
    | ok x =>
      cases h2 : Entry.eval r with
      | error e => simp [h1, h2] at he
      | ok y =>
        cases h3 : x.1.mul y.1 with
        | error e => simp [h1, h2, h3] at he
        | ok z =>
          simp only [h1, h2, h3, Except.ok.injEq, Prod.mk.injEq] at he
          have := ih _ (by assumption)
          simp [← he.2, this]

end CoinDelta
