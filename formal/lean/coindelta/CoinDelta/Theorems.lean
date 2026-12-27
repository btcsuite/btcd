import CoinDelta.Model

-- The case splits below share one simp call, and not every case uses all of it.
set_option linter.unusedSimpArgs false

namespace CoinDelta

/-! ## Any split of the chain gives the sequential result -/

theorem run_append (xs ys : List Op) (st : Option Nat) :
    run (xs ++ ys) st =
      match run xs st with
      | none => none
      | some (st', ms) =>
        match run ys st' with
        | none => none
        | some (st'', ms') => some (st'', ms ++ ms') := by
  induction xs generalizing st with
  | nil => simp only [List.nil_append, run]; split <;> simp_all
  | cons op ops ih =>
    simp only [List.cons_append, run]
    cases h : step st op with
    | none => rfl
    | some r =>
      obtain ⟨st', ms⟩ := r
      simp only [ih]
      cases h1 : run ops st' with
      | none => rfl
      | some r1 =>
        obtain ⟨st1, ms1⟩ := r1
        simp only
        cases run ys st1 with
        | none => rfl
        | some r2 => simp [List.append_assoc]

/-- Merging two deltas is doing one after the other. -/
theorem act_mul (a b : Exact) (st : Option Nat) :
    (match a.act st with
      | none => none
      | some (st', ms) =>
        match b.act st' with
        | none => none
        | some (st'', ms') => some (st'', ms ++ ms')) =
      match a.mul b with
      | none => none
      | some (e, m) =>
        match e.act st with
        | none => none
        | some (st', ms) => some (st', ms ++ m) := by
  cases a with
  | id => cases b <;> cases st <;> simp [Exact.act, Exact.mul]
  | need s p =>
    cases b <;> cases st <;> cases p <;> simp [Exact.act, Exact.mul]
  | fresh p =>
    cases b <;> cases st <;> cases p <;> simp [Exact.act, Exact.mul]

theorem mul_id {a b : Exact} {m : List Match} (h : a.mul b = some (.id, m)) :
    a = .id ∧ b = .id ∧ m = [] := by
  cases a with
  | id => cases b <;> simp_all [Exact.mul]
  | need s p => cases b <;> cases p <;> simp_all [Exact.mul]
  | fresh p => cases b <;> cases p <;> simp_all [Exact.mul]

/-- A range that doesn't touch the outpoint has matched nothing. -/
theorem eval_id {t : Tree} {ms : List Match}
    (h : Exact.eval t = some (.id, ms)) : ms = [] := by
  induction t generalizing ms with
  | empty => simp_all [Exact.eval]
  | leaf op => cases op <;> simp [Exact.eval, Exact.ofOp] at h
  | node l r ihl ihr =>
    simp only [Exact.eval] at h
    cases hl : Exact.eval l with
    | none => simp [hl] at h
    | some x =>
      obtain ⟨a, la⟩ := x
      cases hr : Exact.eval r with
      | none => simp [hl, hr] at h
      | some y =>
        obtain ⟨b, lb⟩ := y
        cases hm : a.mul b with
        | none => simp [hl, hr, hm] at h
        | some z =>
          obtain ⟨e, m⟩ := z
          simp only [hl, hr, hm, Option.some.injEq, Prod.mk.injEq] at h
          obtain ⟨rfl, rfl⟩ := h
          obtain ⟨rfl, rfl, rfl⟩ := mul_id hm
          simp [ihl hl, ihr hr]

/-- Where the match with the state before the range ends up in the sequential
order, when two ranges are joined. -/
theorem act_order {a b e : Exact} {st st1 st2 : Option Nat}
    {ha hb m hs la : List Match} {st' : Option Nat}
    (h1 : a.act st = some (st1, ha)) (h2 : b.act st1 = some (st2, hb))
    (hm : a.mul b = some (e, m)) (h3 : e.act st = some (st', hs))
    (hla : a = .id → la = []) :
    st2 = st' ∧ ha ++ la ++ hb = hs ++ (la ++ m) := by
  rcases a with _ | ⟨s, _ | c⟩ | ⟨_ | c⟩ <;>
    rcases b with _ | ⟨s', p⟩ | ⟨p⟩ <;>
    cases st <;> cases st1 <;> cases e <;> grind [Exact.act, Exact.mul]

/-- **Schedule independence.** However a chain is split into ranges, and in
whatever order the ranges are merged, the result is that of validating it one
operation after another: the same verdict, the same final state, and the same
matches in the same order. -/
theorem eval_run (t : Tree) (st : Option Nat) :
    run t.ops st =
      match Exact.eval t with
      | none => none
      | some (e, ms) =>
        match e.act st with
        | none => none
        | some (st', hs) => some (st', hs ++ ms) := by
  induction t generalizing st with
  | empty => simp [Tree.ops, run, Exact.eval, Exact.act]
  | leaf op =>
    cases op <;> cases st <;>
      simp [Tree.ops, run, step, Exact.eval, Exact.ofOp, Exact.act]
  | node l r ihl ihr =>
    simp only [Tree.ops, run_append, ihl, Exact.eval]
    cases hl : Exact.eval l with
    | none => simp
    | some x =>
      obtain ⟨a, la⟩ := x
      cases hr : Exact.eval r with
      | none => cases h1 : a.act st <;> simp [ihr, hr, h1]
      | some y =>
        obtain ⟨b, lb⟩ := y
        have hmul := act_mul a b st
        cases h1 : a.act st with
        | none =>
          cases hm : a.mul b with
          | none => simp [h1, hm]
          | some z =>
            cases h3 : z.1.act st <;> simp_all
        | some w =>
          obtain ⟨st1, ha⟩ := w
          cases h2 : b.act st1 with
          | none =>
            cases hm : a.mul b with
            | none => simp [ihr, hr, h1, h2, hm]
            | some z => cases h3 : z.1.act st <;> simp_all
          | some w =>
            obtain ⟨st2, hb⟩ := w
            cases hm : a.mul b with
            | none => simp [h1, h2, hm] at hmul
            | some z =>
              obtain ⟨e, m⟩ := z
              cases h3 : e.act st with
              | none => simp [h1, h2, hm, h3] at hmul
              | some w =>
                obtain ⟨st3, hs⟩ := w
                obtain ⟨rfl, hord⟩ := act_order (la := la) h1 h2 hm h3
                  (fun h => eval_id (h ▸ hl))
                simp only [ihr, hr, h1, h2, hm, h3, Option.some.injEq,
                  Prod.mk.injEq, true_and]
                rw [← List.append_assoc (ha ++ la), hord]
                simp [List.append_assoc]

/-! ## What the Go code may forget -/

/-- Forgetting that an outpoint must be absent never changes the result of a
merge that is allowed. -/
theorem erase_mul {a b e : Exact} {m : List Match}
    (h : a.mul b = some (e, m)) :
    a.erase.mul b.erase = .ok (e.erase, m) := by
  cases a with
  | id => cases b <;> simp_all [Exact.mul, Exact.erase, Entry.mul] <;>
      (obtain ⟨rfl, rfl⟩ := h; simp)
  | need s p =>
    cases b <;> cases p <;> simp_all [Exact.mul, Exact.erase, Entry.mul] <;>
      (obtain ⟨rfl, rfl⟩ := h; simp)
  | fresh p =>
    cases b <;> cases p <;> simp_all [Exact.mul, Exact.erase, Entry.mul] <;>
      (obtain ⟨rfl, rfl⟩ := h; simp)

/-- The Go code follows the exact delta for as long as that one exists. -/
theorem erase_eval {t : Tree} {e : Exact} {ms : List Match}
    (h : Exact.eval t = some (e, ms)) :
    Entry.eval t = .ok (e.erase, ms) := by
  induction t generalizing e ms with
  | empty => simp_all [Exact.eval, Entry.eval, Exact.erase]; simp [← h.1]
  | leaf op =>
    simp only [Exact.eval, Option.some.injEq, Prod.mk.injEq] at h
    obtain ⟨rfl, rfl⟩ := h
    cases op <;> simp [Entry.eval, Entry.ofOp, Exact.ofOp, Exact.erase]
  | node l r ihl ihr =>
    simp only [Exact.eval] at h
    cases hl : Exact.eval l with
    | none => simp [hl] at h
    | some x =>
      obtain ⟨a, la⟩ := x
      cases hr : Exact.eval r with
      | none => simp [hl, hr] at h
      | some y =>
        obtain ⟨b, lb⟩ := y
        cases hm : a.mul b with
        | none => simp [hl, hr, hm] at h
        | some z =>
          obtain ⟨e', m⟩ := z
          simp only [hl, hr, hm, Option.some.injEq, Prod.mk.injEq] at h
          obtain ⟨rfl, rfl⟩ := h
          simp [Entry.eval, ihl hl, ihr hr, erase_mul hm]

/-- **No valid chain is refused.** -/
theorem complete {t : Tree} {st : Option Nat} {ms : List Match}
    (h : run t.ops none = some (st, ms)) :
    Entry.eval t = .ok (⟨none, st⟩, ms) := by
  rw [eval_run] at h
  cases he : Exact.eval t with
  | none => simp [he] at h
  | some x =>
    obtain ⟨e, l⟩ := x
    simp only [he] at h
    rw [erase_eval he]
    cases e <;> simp_all [Exact.act, Exact.erase]
    all_goals (try (obtain ⟨rfl, rfl⟩ := h; simp))

theorem creates_append (xs ys : List Op) :
    creates (xs ++ ys) = creates xs + creates ys := by
  induction xs with
  | nil => simp [creates]
  | cons op ops ih => cases op <;> simp [creates, ih] <;> omega

theorem mul_fresh {a b : Exact} {p : Option Nat} {m : List Match}
    (h : a.mul b = some (.fresh p, m)) :
    (∃ q, a = .fresh q) ∨ (∃ q, b = .fresh q) := by
  cases a with
  | fresh q => exact .inl ⟨q, rfl⟩
  | id => cases b <;> simp_all [Exact.mul]
  | need s q => cases b <;> cases q <;> simp_all [Exact.mul]

theorem mul_need {a b : Exact} {s c : Nat} {m : List Match}
    (h : a.mul b = some (.need s (some c), m)) :
    (∃ q d, a = .need q (some d)) ∨ (∃ q d, b = .need q (some d)) ∨
      (∃ q, b = .fresh q) := by
  cases a with
  | id => cases b <;> simp_all [Exact.mul]
  | fresh q => cases b <;> cases q <;> simp_all [Exact.mul]
  | need s' q => cases b <;> cases q <;> simp_all [Exact.mul]

/-- A delta that is fresh, or leaves an output behind, holds a create. -/
theorem creates_pos {t : Tree} {e : Exact} {ms : List Match}
    (h : Exact.eval t = some (e, ms))
    (he : (∃ p, e = .fresh p) ∨ (∃ s c, e = .need s (some c))) :
    1 ≤ creates t.ops := by
  induction t generalizing e ms with
  | empty =>
    simp only [Exact.eval, Option.some.injEq, Prod.mk.injEq] at h
    obtain ⟨rfl, _⟩ := h
    simp at he
  | leaf op =>
    simp only [Exact.eval, Option.some.injEq, Prod.mk.injEq] at h
    obtain ⟨rfl, _⟩ := h
    cases op <;> simp_all [Exact.ofOp, Tree.ops, creates]
  | node l r ihl ihr =>
    simp only [Exact.eval] at h
    cases hl : Exact.eval l with
    | none => simp [hl] at h
    | some x =>
      obtain ⟨a, la⟩ := x
      cases hr : Exact.eval r with
      | none => simp [hl, hr] at h
      | some y =>
        obtain ⟨b, lb⟩ := y
        cases hm : a.mul b with
        | none => simp [hl, hr, hm] at h
        | some z =>
          obtain ⟨e', m⟩ := z
          simp only [hl, hr, hm, Option.some.injEq, Prod.mk.injEq] at h
          obtain ⟨rfl, _⟩ := h
          simp only [Tree.ops, creates_append]
          rcases he with ⟨p, rfl⟩ | ⟨s, c, rfl⟩
          · rcases mul_fresh hm with hq | hq
            · have := ihl hl (.inl hq); omega
            · have := ihr hr (.inl hq); omega
          · rcases mul_need hm with hq | hq | hq
            · have := ihl hl (.inr hq); omega
            · have := ihr hr (.inr hq); omega
            · have := ihr hr (.inl hq); omega

/-- When the Go code goes on after the chain has already become invalid, it
holds a spend that nothing will ever resolve. -/
theorem stuck {t : Tree} {g : Entry} {ms : List Match}
    (hc : creates t.ops ≤ 1) (hx : Exact.eval t = none)
    (hg : Entry.eval t = .ok (g, ms)) :
    1 ≤ creates t.ops ∧ ∃ s, g.spend = some s := by
  induction t generalizing g ms with
  | empty => simp [Exact.eval] at hx
  | leaf op => simp [Exact.eval] at hx
  | node l r ihl ihr =>
    simp only [Tree.ops, creates_append] at hc ⊢
    simp only [Entry.eval] at hg
    cases hgl : Entry.eval l with
    | error e => simp [hgl] at hg
    | ok x =>
      obtain ⟨ga, la⟩ := x
      cases hgr : Entry.eval r with
      | error e => simp [hgl, hgr] at hg
      | ok y =>
        obtain ⟨gb, lb⟩ := y
        cases hgm : ga.mul gb with
        | error e => simp [hgl, hgr, hgm] at hg
        | ok z =>
          obtain ⟨g', m⟩ := z
          simp only [hgl, hgr, hgm, Except.ok.injEq, Prod.mk.injEq] at hg
          obtain ⟨rfl, _⟩ := hg
          cases hl : Exact.eval l with
          | none =>
            obtain ⟨h1, s, hs⟩ := ihl (by omega) hl hgl
            refine ⟨by omega, s, ?_⟩
            exact mul_keeps hgm hs
          | some x =>
            obtain ⟨a, la'⟩ := x
            have hea := erase_eval hl
            rw [hgl] at hea
            simp only [Except.ok.injEq, Prod.mk.injEq] at hea
            cases hr : Exact.eval r with
            | none =>
              obtain ⟨h1, s, hs⟩ := ihr (by omega) hr hgr
              refine ⟨by omega, ?_⟩
              have hno : ga.create = none := by
                rw [hea.1]
                cases ha : a with
                | id => rfl
                | fresh p =>
                  have := creates_pos hl (.inl ⟨p, ha⟩); omega
                | need s p =>
                  cases p with
                  | none => rfl
                  | some c =>
                    have := creates_pos hl (.inr ⟨s, c, ha⟩); omega
              exact mul_passes hgm hno hs
            | some y =>
              obtain ⟨b, lb'⟩ := y
              have heb := erase_eval hr
              rw [hgr] at heb
              simp only [Except.ok.injEq, Prod.mk.injEq] at heb
              have hm : a.mul b = none := by
                simp only [Exact.eval, hl, hr] at hx
                cases hm : a.mul b with
                | none => rfl
                | some z => simp [hm] at hx
              rw [hea.1, heb.1] at hgm
              have pa := fun h => creates_pos hl h
              have pb := fun h => creates_pos hr h
              exact stuck_mul hc hm hgm pa pb
where
  mul_keeps {a b g : Entry} {m : List Match} {s : Nat}
      (h : a.mul b = .ok (g, m)) (hs : a.spend = some s) :
      g.spend = some s := by
    obtain ⟨as, ac⟩ := a; obtain ⟨bs, bc⟩ := b
    cases as <;> cases ac <;> cases bs <;> cases bc <;>
      simp_all [Entry.mul] <;> (obtain ⟨rfl, _⟩ := h; simp)
  mul_passes {a b g : Entry} {m : List Match} {s : Nat}
      (h : a.mul b = .ok (g, m)) (ha : a.create = none)
      (hs : b.spend = some s) : ∃ s, g.spend = some s := by
    obtain ⟨as, ac⟩ := a; obtain ⟨bs, bc⟩ := b
    cases as <;> cases bc <;>
      simp_all [Entry.mul] <;> (obtain ⟨rfl, _⟩ := h; simp)
  stuck_mul {a b : Exact} {g : Entry} {m : List Match} {x y : Nat}
      (hc : x + y ≤ 1) (hm : a.mul b = none)
      (hg : a.erase.mul b.erase = .ok (g, m))
      (pa : ((∃ p, a = .fresh p) ∨ ∃ s c, a = .need s (some c)) → 1 ≤ x)
      (pb : ((∃ p, b = .fresh p) ∨ ∃ s c, b = .need s (some c)) → 1 ≤ y) :
      1 ≤ x + y ∧ ∃ s, g.spend = some s := by
    cases a with
    | id => cases b <;> simp [Exact.mul] at hm
    | need s p =>
      cases p with
      | none =>
        cases b with
        | id => simp [Exact.mul] at hm
        | fresh q => simp [Exact.mul] at hm
        | need s' q => cases q <;> simp [Exact.erase, Entry.mul] at hg
      | some c =>
        have h1 := pa (.inr ⟨s, c, rfl⟩)
        cases b with
        | id => simp [Exact.mul] at hm
        | need s' q => simp [Exact.mul] at hm
        | fresh q => have h2 := pb (.inl ⟨q, rfl⟩); omega
    | fresh p =>
      have h1 := pa (.inl ⟨p, rfl⟩)
      cases b with
      | id => simp [Exact.mul] at hm
      | fresh q => have h2 := pb (.inl ⟨q, rfl⟩); omega
      | need s q =>
        cases p with
        | some c => simp [Exact.mul] at hm
        | none =>
          cases q <;> simp [Exact.erase, Entry.mul] at hg <;>
            (obtain ⟨rfl, _⟩ := hg; exact ⟨by omega, s, rfl⟩)

/-- **No invalid chain is accepted**, provided that it creates the outpoint at
most once. If the merges of a chain that starts at the first block succeed and
leave no spend unresolved, the chain is valid, and the delta is its UTXO set. -/
theorem sound {t : Tree} {st : Option Nat} {ms : List Match}
    (hc : creates t.ops ≤ 1)
    (h : Entry.eval t = .ok (⟨none, st⟩, ms)) :
    run t.ops none = some (st, ms) := by
  cases he : Exact.eval t with
  | none =>
    obtain ⟨_, s, hs⟩ := stuck hc he h
    simp at hs
  | some x =>
    obtain ⟨e, l⟩ := x
    have h2 := erase_eval he
    rw [h] at h2
    rw [eval_run, he]
    cases e <;> simp_all [Exact.act, Exact.erase]

/-- The proviso is needed. This chain creates an output twice, and spends it
twice. The first two operations of the second range hide the duplicate. -/
theorem unsound_without_uniqueness :
    let t := Tree.node (.leaf (.create 1))
      (.node (.node (.leaf (.create 2)) (.leaf (.spend 1))) (.leaf (.spend 2)))
    Entry.eval t = .ok (⟨none, none⟩, [(1, 2), (2, 1)]) ∧
      run t.ops none = none :=
  ⟨rfl, rfl⟩

end CoinDelta
