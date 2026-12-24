/-
SlotAlloc.lean — LLGo NewGen Formal Verification (Group 3: Safepoint Root Slot Allocation)

Target package/rule:
  internal/ssa/coloring.go (`DefaultMaxColorNodes = 4096`, `ColorCoLive`, `ColorCompatible`)
  and internal/liveness/liveness.go (`Plan`, `assignSlots`, per-safepoint `StackMap`
  `LivePtrs` bitmap + `Bindings`).

Model & assumptions:
  Given a finite set of safepoints `SP` and canonical base GC roots `Root` (`Nat`),
  each safepoint `sp` has an expected set of live base roots `liveAt sp : List Root`
  (with no duplicates). A `Plan` specifies `shadowSlots : Nat`, a root-to-slot assignment
  `valueSlot : Root → Option Nat`, and per-safepoint `(bindings, bitmap)` maps.
  `ValidPlan` asserts the four properties checked independently in `verify_formal_test.go`:
    1. Every root live at `sp` has a slot `s < shadowSlots` and appears in `bindings sp`.
    2. Every `(s, r)` in `bindings sp` has `r ∈ liveAt sp`, `valueSlot r = some s`, `s < shadowSlots`.
    3. Distinct roots live at the same safepoint occupy distinct shadow slots (no collision).
    4. Exact bitmap-bindings consistency: `bitmap sp s = true ↔ ∃ r, (s, r) ∈ bindings sp`.

Proved theorems:
  1. `coloring_yields_valid_plan`: ANY interference-respecting coloring (assigning distinct
     in-range slots to roots co-live at any safepoint) produces a `ValidPlan` when
     `buildStackMap` derives `bindings` and `bitmap` from `liveAt` and `valueSlot`.
  2. `compatible_coloring_yields_valid_plan`: ANY equivalence-class compatible coloring
     (`ssa.ColorCompatible`, where two roots sharing a slot both avoid interference AND
     belong to the same compatibility class `cls`) yields both a `ValidPlan` and
     slot-class homogeneity (`valueSlot r1 = valueSlot r2 → cls r1 = cls r2`).
  3. `linear_fallback_yields_valid_plan`: The `> 4096` linear fallback (assigning each
     live root its unique index in a deduplicated root table) unconditionally satisfies
     the interference-coloring hypothesis and therefore yields a `ValidPlan`.
  4. `disjoint_roots_reuse_slot_valid`: Two non-overlapping roots at distinct safepoints
     sharing slot `0` (`shadowSlots = 1`) satisfy `ValidPlan`.
  5. `missing_root_invalid`, `collision_invalid`, `bitmap_mismatch_invalid`: All three
     injected mutant classes are proved to violate `ValidPlan`.

Tie to code:
  Mirrors `internal/ssa/coloring.go` (`ColorCoLive`, `ColorCompatible`) and
  `internal/liveness/liveness.go` (`Analyze`, `assignSlots`); runtime outputs on both
  `<= 4096` and `> 4096` inputs are checked independently in
  `internal/liveness/verify_formal_test.go` and `internal/ssa/coloring_test.go`.
-/

namespace LLGoNewGen.SlotAlloc

abbrev Root := Nat
abbrev SP := Nat
abbrev Slot := Nat

structure StackMap where
  bindings : List (Slot × Root)
  bitmap   : Slot → Bool

structure Plan where
  shadowSlots : Nat
  valueSlot   : Root → Option Slot
  maps        : SP → StackMap

/-- Independent validity specification for a safepoint root Plan. -/
def ValidPlan (sps : List SP) (liveAt : SP → List Root) (p : Plan) : Prop :=
  ∀ sp ∈ sps,
    let sm := p.maps sp
    -- (1) Completeness: every live root has an in-range slot and binding.
    (∀ r ∈ liveAt sp, ∃ s, p.valueSlot r = some s ∧ s < p.shadowSlots ∧ (s, r) ∈ sm.bindings) ∧
    -- (2) Soundness: every binding belongs to a live root with matching in-range slot.
    (∀ s r, (s, r) ∈ sm.bindings → r ∈ liveAt sp ∧ p.valueSlot r = some s ∧ s < p.shadowSlots) ∧
    -- (3) No same-safepoint slot collision between distinct live roots.
    (∀ r1 ∈ liveAt sp, ∀ r2 ∈ liveAt sp, ∀ s,
      p.valueSlot r1 = some s → p.valueSlot r2 = some s → r1 = r2) ∧
    -- (4) Exact bitmap <-> bindings correspondence.
    (∀ s, sm.bitmap s = true ↔ ∃ r, (s, r) ∈ sm.bindings)

/-- Canonical StackMap construction from `liveAt` and `valueSlot` (models the StackMap
    loop in `Analyze` in `internal/liveness/liveness.go`, paired with `ssa.ColorCoLive`
    and `ssa.ColorCompatible` in `internal/ssa/coloring.go`). -/
def buildBindings (valueSlot : Root → Option Slot) (roots : List Root) : List (Slot × Root) :=
  roots.filterMap fun r => (valueSlot r).map fun s => (s, r)

def buildBitmap (bindings : List (Slot × Root)) (s : Slot) : Bool :=
  bindings.any fun sr => decide (sr.1 = s)

def buildPlan (shadowSlots : Nat) (valueSlot : Root → Option Slot) (liveAt : SP → List Root) : Plan :=
  { shadowSlots := shadowSlots
  , valueSlot := valueSlot
  , maps := fun sp =>
      let b := buildBindings valueSlot (liveAt sp)
      { bindings := b, bitmap := buildBitmap b } }

theorem mem_buildBindings_iff (valueSlot : Root → Option Slot) (roots : List Root) (s : Slot) (r : Root) :
    (s, r) ∈ buildBindings valueSlot roots ↔ r ∈ roots ∧ valueSlot r = some s := by
  induction roots with
  | nil => simp [buildBindings]
  | cons x xs ih =>
      simp only [buildBindings, List.filterMap_cons, List.mem_cons]
      cases hslot : valueSlot x with
      | none =>
          simp only [Option.map_none]
          constructor
          · intro h
            have ⟨h1, h2⟩ := (ih).mp h
            exact ⟨Or.inr h1, h2⟩
          · rintro ⟨rfl | hmem, hsr⟩
            · rw [hslot] at hsr; cases hsr
            · exact (ih).mpr ⟨hmem, hsr⟩
      | some sx =>
          simp only [Option.map_some, List.mem_cons]
          constructor
          · rintro (heq | htail)
            · have ⟨hs, hr⟩ := Prod.mk.inj heq
              subst hs; subst hr
              exact ⟨Or.inl rfl, hslot⟩
            · have ⟨h1, h2⟩ := (ih).mp htail
              exact ⟨Or.inr h1, h2⟩
          · rintro ⟨rfl | hmem, hsr⟩
            · rw [hslot] at hsr
              have hs := Option.some.inj hsr
              subst hs
              exact Or.inl rfl
            · exact Or.inr ((ih).mpr ⟨hmem, hsr⟩)

theorem buildBitmap_iff (bindings : List (Slot × Root)) (s : Slot) :
    buildBitmap bindings s = true ↔ ∃ r, (s, r) ∈ bindings := by
  unfold buildBitmap
  rw [List.any_eq_true]
  constructor
  · rintro ⟨⟨s', r⟩, hmem, hdec⟩
    have hs : s' = s := of_decide_eq_true hdec
    subst hs
    exact ⟨r, hmem⟩
  · rintro ⟨r, hmem⟩
    exact ⟨(s, r), hmem, by simp⟩

/-- Theorem 1: Any interference-respecting slot coloring yields a ValidPlan. -/
theorem coloring_yields_valid_plan
    (sps : List SP)
    (liveAt : SP → List Root)
    (shadowSlots : Nat)
    (valueSlot : Root → Option Slot)
    (hbound : ∀ sp ∈ sps, ∀ r ∈ liveAt sp, ∃ s, valueSlot r = some s ∧ s < shadowSlots)
    (hdisj : ∀ sp ∈ sps, ∀ r1 ∈ liveAt sp, ∀ r2 ∈ liveAt sp, ∀ s,
      valueSlot r1 = some s → valueSlot r2 = some s → r1 = r2) :
    ValidPlan sps liveAt (buildPlan shadowSlots valueSlot liveAt) := by
  intro sp hsp
  refine ⟨?_, ?_, hdisj sp hsp, ?_⟩
  · intro r hr
    rcases hbound sp hsp r hr with ⟨s, hs, hlt⟩
    refine ⟨s, hs, hlt, ?_⟩
    exact (mem_buildBindings_iff valueSlot (liveAt sp) s r).mpr ⟨hr, hs⟩
  · intro s r hmem
    rcases (mem_buildBindings_iff valueSlot (liveAt sp) s r).mp hmem with ⟨hr, hs⟩
    rcases hbound sp hsp r hr with ⟨s', hs', hlt⟩
    rw [hs] at hs'
    have heq := Option.some.inj hs'
    subst heq
    exact ⟨hr, hs, hlt⟩
  · intro s
    exact buildBitmap_iff (buildBindings valueSlot (liveAt sp)) s

/-- Theorem 2: Equivalence-class compatible coloring (`ssa.ColorCompatible`) yields both
    a `ValidPlan` and per-slot compatibility-class homogeneity (e.g. identical Go types
    or single-word GC pointers in coroutine frames). -/
theorem compatible_coloring_yields_valid_plan
    {Class : Type}
    (sps : List SP)
    (liveAt : SP → List Root)
    (shadowSlots : Nat)
    (cls : Root → Class)
    (valueSlot : Root → Option Slot)
    (hbound : ∀ sp ∈ sps, ∀ r ∈ liveAt sp, ∃ s, valueSlot r = some s ∧ s < shadowSlots)
    (hdisj : ∀ sp ∈ sps, ∀ r1 ∈ liveAt sp, ∀ r2 ∈ liveAt sp, ∀ s,
      valueSlot r1 = some s → valueSlot r2 = some s → r1 = r2)
    (hcompat : ∀ r1 r2 s, valueSlot r1 = some s → valueSlot r2 = some s → cls r1 = cls r2) :
    ValidPlan sps liveAt (buildPlan shadowSlots valueSlot liveAt) ∧
    (∀ r1 r2 s, valueSlot r1 = some s → valueSlot r2 = some s → cls r1 = cls r2) :=
  ⟨coloring_yields_valid_plan sps liveAt shadowSlots valueSlot hbound hdisj, hcompat⟩

/-- Linear fallback (> 4096 canonical roots): assigns each root in a duplicate-free
    canonical root table `rootIDs` its unique position `0 .. rootIDs.length - 1`. -/
def linearSlot (rootIDs : List Root) (r : Root) : Option Slot :=
  rootIDs.idxOf? r

/-- Theorem 2: The `> 4096` linear fallback unconditionally yields a ValidPlan
    whenever every live root is present in `rootIDs` (regardless of `rootIDs.length`). -/
theorem linear_fallback_yields_valid_plan
    (sps : List SP)
    (liveAt : SP → List Root)
    (rootIDs : List Root)
    (hcover : ∀ sp ∈ sps, ∀ r ∈ liveAt sp, r ∈ rootIDs) :
    ValidPlan sps liveAt (buildPlan rootIDs.length (linearSlot rootIDs) liveAt) := by
  apply coloring_yields_valid_plan
  · intro sp hsp r hr
    have hmem := hcover sp hsp r hr
    cases hopt : rootIDs.idxOf? r with
    | none =>
        have hnotmem := List.idxOf?_eq_none_iff.mp hopt
        exact False.elim (hnotmem hmem)
    | some s =>
        exact ⟨s, hopt, (List.idxOf?_eq_some_iff.mp hopt).1⟩
  · intro sp _ r1 _ r2 _ s h1 h2
    have g1 := (List.idxOf?_eq_some_iff.mp h1).2.1
    have g2 := (List.idxOf?_eq_some_iff.mp h2).2.1
    rw [g1] at g2
    exact g2

/-- Theorem 3: Non-overlapping roots at distinct safepoints can legally reuse slot 0. -/
theorem disjoint_roots_reuse_slot_valid :
    let sps : List SP := [0, 1]
    let liveAt : SP → List Root := fun sp => if sp = 0 then [10] else [20]
    let valueSlot : Root → Option Slot := fun r => if r = 10 ∨ r = 20 then some 0 else none
    ValidPlan sps liveAt (buildPlan 1 valueSlot liveAt) := by
  dsimp only
  apply coloring_yields_valid_plan
  · intro sp hsp r hr
    simp only [List.mem_cons, List.not_mem_nil, or_false] at hsp
    rcases hsp with rfl | rfl
    · simp only [ite_true, List.mem_singleton] at hr
      subst hr
      exact ⟨0, by simp, Nat.zero_lt_one⟩
    · simp only [show (1 : SP) ≠ 0 by decide, ite_false, List.mem_singleton] at hr
      subst hr
      exact ⟨0, by simp, Nat.zero_lt_one⟩
  · intro sp hsp r1 hr1 r2 hr2 _ _ _
    simp only [List.mem_cons, List.not_mem_nil, or_false] at hsp
    rcases hsp with rfl | rfl
    · simp only [ite_true, List.mem_singleton] at hr1 hr2
      rw [hr1, hr2]
    · simp only [show (1 : SP) ≠ 0 by decide, ite_false, List.mem_singleton] at hr1 hr2
      rw [hr1, hr2]

/-- Mutant 1 (missing root): omitting a live root from `bindings` violates `ValidPlan`. -/
theorem missing_root_invalid :
    let sps : List SP := [0]
    let liveAt : SP → List Root := fun _ => [10, 20]
    let p : Plan :=
      { shadowSlots := 2
      , valueSlot := fun r => if r = 10 then some 0 else if r = 20 then some 1 else none
      , maps := fun _ => { bindings := [(0, 10)], bitmap := fun s => decide (s = 0) } }
    ¬ ValidPlan sps liveAt p := by
  dsimp only
  intro hvalid
  have ⟨hcomp, _, _, _⟩ := hvalid 0 List.mem_cons_self
  rcases hcomp 20 (by simp) with ⟨s, _, _, hbind⟩
  simp at hbind

/-- Mutant 2 (same-safepoint slot collision): assigning two co-live roots to slot 0 violates `ValidPlan`. -/
theorem collision_invalid :
    let sps : List SP := [0]
    let liveAt : SP → List Root := fun _ => [10, 20]
    let valueSlot : Root → Option Slot := fun r => if r = 10 ∨ r = 20 then some 0 else none
    ¬ ValidPlan sps liveAt (buildPlan 1 valueSlot liveAt) := by
  dsimp only
  intro hvalid
  have ⟨_, _, hdisj, _⟩ := hvalid 0 List.mem_cons_self
  have h10 : (if (10 : Root) = 10 ∨ (10 : Root) = 20 then some (0 : Slot) else none) = some 0 := by simp
  have h20 : (if (20 : Root) = 10 ∨ (20 : Root) = 20 then some (0 : Slot) else none) = some 0 := by simp
  have heq : (10 : Nat) = 20 := hdisj 10 (by simp) 20 (by simp) 0 h10 h20
  omega

/-- Mutant 3 (bitmap vs bindings mismatch): bitmap bit 0 false while `(0, 10)` is bound violates `ValidPlan`. -/
theorem bitmap_mismatch_invalid :
    let sps : List SP := [0]
    let liveAt : SP → List Root := fun _ => [10]
    let p : Plan :=
      { shadowSlots := 1
      , valueSlot := fun r => if r = 10 then some 0 else none
      , maps := fun _ => { bindings := [(0, 10)], bitmap := fun _ => false } }
    ¬ ValidPlan sps liveAt p := by
  dsimp only
  intro hvalid
  have ⟨_, _, _, hbm⟩ := hvalid 0 List.mem_cons_self
  have htrue : false = true := (hbm 0).mpr ⟨10, List.mem_cons_self⟩
  cases htrue

#print axioms coloring_yields_valid_plan
#print axioms compatible_coloring_yields_valid_plan
#print axioms linear_fallback_yields_valid_plan
#print axioms disjoint_roots_reuse_slot_valid
#print axioms missing_root_invalid
#print axioms collision_invalid
#print axioms bitmap_mismatch_invalid

end LLGoNewGen.SlotAlloc
