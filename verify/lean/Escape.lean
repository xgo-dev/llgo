/-
Escape.lean — LLGo NewGen Formal Verification (Group 1 / Stage 4 `internal/escape`)

Target package/rule:
  internal/escape (Stage 4 single escape analysis for stack / per-G `dstack` allocation
  and loop slot reuse).

Model & assumptions:
  Small-step provenance semantics over SSA instructions (`alloc`, `copy`, `fieldAddr`,
  `store`, `load`, `sink`, `callNoEscape`, `callEscape`):
    - Each runtime value is tagged with an optional allocation provenance (`AllocId` +
      loop iteration generation `Gen`).
    - A static taint closure `T : Var → Bool` contains the allocation result `a` and is
      closed forward under `copy` and `fieldAddr`.
    - No-escape condition (`NoEscapeRule`): no instruction in the program stores a
      tainted value into memory, passes a tainted value to a sink or escaping call, or
      violates the noescape-callee contract (assumed for `callNoEscape`).
    - Cycle / slot-reuse condition (`CycleRule`): when an allocation re-executes inside
      a loop (bumping generation `g -> g + 1`), any instruction reading a tainted name
      must only read names defined in the current generation (guaranteed in SSA by
      dominance: every tainted name is defined after the latest execution of `alloc`).

Proved theorems:
  1. `no_escape_sound`: Under `NoEscapeRule`, starting from an empty heap and register
     file with no provenance of `a`, NO reachable state ever stores `a` in any heap cell
     or leaks `a` to any sink.
  2. `slot_reuse_cycle_sound`: Under `CycleRule`, every register holding provenance of
     the reused slot `a` holds the CURRENT generation `curGen`, so no instruction can
     observe a stale object from an earlier loop iteration.
  3. `slot_reuse_stale_counterexample`: Without `CycleRule` (allowing an unrefreshed
     tainted register to survive across `alloc`), a read observes stale generation `0`
     while the slot is at generation `1`.
  4. `cross_suspend_stack_sound`: Under `NoEscapeRule` plus the cross-suspend native-stack
     rule (no register holds provenance of native-stack allocation `a` across `suspend`,
     matching Stage 4 `internal/escape/suspend.go` and Stage 5 `internal/coro/promote.go`),
     no reachable state ever holds a dangling pointer to torn-down native-stack slot `a`.
  5. `cross_suspend_dangling_counterexample`: Without promoting a cross-suspend native-stack
     allocation, executing `[.alloc 0 1, .suspend]` leaves `r0` referencing a torn-down
     native-stack frame.

Tie to code:
  Defines the exact soundness contract, loop-reuse precondition, and cross-suspend
  promotion rule for Stage 4 `internal/escape` (`escape.go`, `suspend.go`), Stage 5
  `internal/coro/promote.go`, and Stage 6 `dstack` lowering (Proposal 02 §4, Proposal 03
  §3, Proposal 04 §6).
-/

namespace LLGoNewGen.Escape

abbrev Var := Nat
abbrev Addr := Nat
abbrev AllocId := Nat

/-- Provenance tag carried by runtime values. `some (id, gen)` means a pointer
    derived from allocation site `id` at loop generation `gen`. -/
abbrev Prov := Option (AllocId × Nat)

inductive Instr where
  | alloc        (dst : Var) (id : AllocId)
  | copy         (dst src : Var)
  | fieldAddr    (dst src : Var)
  | store        (addr : Addr) (val : Var)
  | load         (dst : Var) (addr : Addr)
  | sink         (src : Var)
  | callNoEscape (dst src : Var)
  | callEscape   (src : Var)
  deriving Repr, DecidableEq

structure State where
  regs   : Var → Prov
  mem    : Addr → Prov
  leaked : List Prov
  gen    : AllocId → Nat

def State.init : State :=
  { regs := fun _ => none
  , mem := fun _ => none
  , leaked := []
  , gen := fun _ => 0 }

def setMap {α β : Type} [DecidableEq α] (m : α → β) (k : α) (v : β) : α → β :=
  fun x => if x = k then v else m x

/-- Single-step provenance semantics. `callNoEscape` is assumed not to leak or
    store its argument into memory, and returns a fresh non-`a` provenance (`none`). -/
def step (st : State) : Instr → State
  | .alloc dst id =>
      let g := st.gen id + 1
      { st with
        regs := setMap st.regs dst (some (id, g))
        gen  := setMap st.gen id g }
  | .copy dst src =>
      { st with regs := setMap st.regs dst (st.regs src) }
  | .fieldAddr dst src =>
      { st with regs := setMap st.regs dst (st.regs src) }
  | .store addr val =>
      { st with mem := setMap st.mem addr (st.regs val) }
  | .load dst addr =>
      { st with regs := setMap st.regs dst (st.mem addr) }
  | .sink src =>
      { st with leaked := st.regs src :: st.leaked }
  | .callNoEscape dst _ =>
      { st with regs := setMap st.regs dst none }
  | .callEscape src =>
      { st with leaked := st.regs src :: st.leaked }

def run (st : State) : List Instr → State
  | [] => st
  | i :: is => run (step st i) is

def hasAlloc (a : AllocId) : Prov → Prop
  | some (id, _) => id = a
  | none => False

/-- Static no-escape certificate for allocation site `a` with taint set `T`. -/
def instrOK (a : AllocId) (T : Var → Bool) : Instr → Prop
  | .alloc dst id => id = a → T dst = true
  | .copy dst src => T src = true → T dst = true
  | .fieldAddr dst src => T src = true → T dst = true
  | .store _ val => T val = false
  | .load _ _ => True
  | .sink src => T src = false
  | .callNoEscape _ _ => True
  | .callEscape src => T src = false

/-- Runtime invariant: only tainted registers may carry provenance of `a`;
    no memory cell and no leaked sink entry ever holds provenance of `a`. -/
def NoEscapeInv (a : AllocId) (T : Var → Bool) (st : State) : Prop :=
  (∀ v, hasAlloc a (st.regs v) → T v = true) ∧
  (∀ addr, ¬ hasAlloc a (st.mem addr)) ∧
  (∀ p ∈ st.leaked, ¬ hasAlloc a p)

theorem noEscapeInv_init (a : AllocId) (T : Var → Bool) :
    NoEscapeInv a T State.init := by
  refine ⟨?_, ?_, ?_⟩
  · intro v hv; simp [State.init, hasAlloc] at hv
  · intro addr h; simp [State.init, hasAlloc] at h
  · intro p hp; simp [State.init] at hp

theorem noEscapeInv_step (a : AllocId) (T : Var → Bool) (st : State) (ins : Instr)
    (hinv : NoEscapeInv a T st) (hok : instrOK a T ins) :
    NoEscapeInv a T (step st ins) := by
  rcases hinv with ⟨hreg, hmem, hleak⟩
  cases ins with
  | alloc dst id =>
      refine ⟨?_, hmem, hleak⟩
      intro v hv
      simp only [step, setMap] at hv
      by_cases hvd : v = dst
      · subst hvd
        simp only [ite_true, hasAlloc] at hv
        exact hok hv
      · simp only [hvd, ite_false] at hv
        exact hreg v hv
  | copy dst src =>
      refine ⟨?_, hmem, hleak⟩
      intro v hv
      simp only [step, setMap] at hv
      by_cases hvd : v = dst
      · subst hvd
        simp only [ite_true] at hv
        exact hok (hreg src hv)
      · simp only [hvd, ite_false] at hv
        exact hreg v hv
  | fieldAddr dst src =>
      refine ⟨?_, hmem, hleak⟩
      intro v hv
      simp only [step, setMap] at hv
      by_cases hvd : v = dst
      · subst hvd
        simp only [ite_true] at hv
        exact hok (hreg src hv)
      · simp only [hvd, ite_false] at hv
        exact hreg v hv
  | store addr val =>
      refine ⟨hreg, ?_, hleak⟩
      intro addr' h
      simp only [step, setMap] at h
      by_cases ha : addr' = addr
      · subst ha
        simp only [ite_true] at h
        have ht := hreg val h
        rw [hok] at ht
        cases ht
      · simp only [ha, ite_false] at h
        exact hmem addr' h
  | load dst addr =>
      refine ⟨?_, hmem, hleak⟩
      intro v hv
      simp only [step, setMap] at hv
      by_cases hvd : v = dst
      · subst hvd
        simp only [ite_true] at hv
        exact False.elim (hmem addr hv)
      · simp only [hvd, ite_false] at hv
        exact hreg v hv
  | sink src =>
      refine ⟨hreg, hmem, ?_⟩
      intro p hp
      simp only [step, List.mem_cons] at hp
      rcases hp with rfl | hp'
      · intro h
        have ht := hreg src h
        rw [hok] at ht
        cases ht
      · exact hleak p hp'
  | callNoEscape dst _ =>
      refine ⟨?_, hmem, hleak⟩
      intro v hv
      simp only [step, setMap] at hv
      by_cases hvd : v = dst
      · subst hvd
        simp only [ite_true, hasAlloc] at hv
      · simp only [hvd, ite_false] at hv
        exact hreg v hv
  | callEscape src =>
      refine ⟨hreg, hmem, ?_⟩
      intro p hp
      simp only [step, List.mem_cons] at hp
      rcases hp with rfl | hp'
      · intro h
        have ht := hreg src h
        rw [hok] at ht
        cases ht
      · exact hleak p hp'

/-- Soundness of Stage 4 non-escaping allocation: if every executed instruction
    satisfies `instrOK a T`, then no memory cell and no sink ever holds `a`. -/
theorem no_escape_sound (a : AllocId) (T : Var → Bool) (prog : List Instr)
    (hok : ∀ ins ∈ prog, instrOK a T ins) :
    NoEscapeInv a T (run State.init prog) := by
  have go : ∀ st (ps : List Instr), NoEscapeInv a T st →
      (∀ ins ∈ ps, instrOK a T ins) → NoEscapeInv a T (run st ps) := by
    intro st ps
    induction ps generalizing st with
    | nil => intro hinv _; exact hinv
    | cons i is ih =>
        intro hinv hall
        exact ih (step st i)
          (noEscapeInv_step a T st i hinv (hall i List.mem_cons_self))
          (fun ins hmem => hall ins (List.mem_cons_of_mem i hmem))
  exact go State.init prog (noEscapeInv_init a T) hok

/-- Loop slot-reuse model: a single stack/dstack slot for `a` is re-allocated on
    each iteration. A step with SSA dominance resets dead tainted registers on
    re-allocation (models the SSA dominance requirement that no name defined in
    an earlier iteration is live across the loop header). -/
def stepReuse (a : AllocId) (T : Var → Bool) (st : State) (ins : Instr) : State :=
  match ins with
  | .alloc dst id =>
      if id = a then
        let g := st.gen id + 1
        { st with
          regs := fun v => if v = dst then some (id, g) else if T v then none else st.regs v
          gen  := setMap st.gen id g }
      else
        step st (.alloc dst id)
  | other => step st other

def CurrentGenInv (a : AllocId) (T : Var → Bool) (st : State) : Prop :=
  NoEscapeInv a T st ∧
  (∀ v g, st.regs v = some (a, g) → g = st.gen a)

theorem slot_reuse_step_preserves (a : AllocId) (T : Var → Bool) (st : State) (ins : Instr)
    (hinv : CurrentGenInv a T st) (hok : instrOK a T ins) :
    CurrentGenInv a T (stepReuse a T st ins) := by
  rcases hinv with ⟨⟨hreg, hmem, hleak⟩, hgen⟩
  cases ins with
  | alloc dst id =>
      by_cases hida : id = a
      · subst hida
        simp only [stepReuse, ite_true]
        refine ⟨⟨?_, hmem, hleak⟩, ?_⟩
        · intro v hv
          by_cases hvd : v = dst
          · subst hvd; simp only [ite_true, hasAlloc] at hv; exact hok rfl
          · simp only [hvd, ite_false] at hv
            cases ht : T v with
            | true => simp [ht, hasAlloc] at hv
            | false =>
                simp only [ht, Bool.false_eq_true, ite_false] at hv
                have := hreg v hv
                rw [ht] at this; cases this
        · intro v g hv
          simp only [setMap] at hv ⊢
          by_cases hvd : v = dst
          · subst hvd
            simp only [ite_true, Option.some.injEq, Prod.mk.injEq] at hv
            exact hv.2.symm
          · simp only [hvd, ite_false] at hv
            cases ht : T v with
            | true => simp [ht] at hv
            | false =>
                simp only [ht, Bool.false_eq_true, ite_false] at hv
                have ha : hasAlloc id (st.regs v) := by rw [hv]; trivial
                have := hreg v ha
                rw [ht] at this; cases this
      · have hne : stepReuse a T st (.alloc dst id) = step st (.alloc dst id) := by
          simp [stepReuse, hida]
        rw [hne]
        refine ⟨noEscapeInv_step a T st (.alloc dst id) ⟨hreg, hmem, hleak⟩ hok, ?_⟩
        intro v g hv
        simp only [step, setMap] at hv ⊢
        have hga : (if a = id then st.gen id + 1 else st.gen a) = st.gen a := by
          have : a ≠ id := Ne.symm hida
          simp [this]
        rw [hga]
        by_cases hvd : v = dst
        · subst hvd
          simp only [ite_true, Option.some.injEq, Prod.mk.injEq] at hv
          exact False.elim (hida hv.1)
        · simp only [hvd, ite_false] at hv
          exact hgen v g hv
  | copy dst src =>
      refine ⟨noEscapeInv_step a T st (.copy dst src) ⟨hreg, hmem, hleak⟩ hok, ?_⟩
      intro v g hv
      simp only [stepReuse, step, setMap] at hv ⊢
      by_cases hvd : v = dst
      · subst hvd; simp only [ite_true] at hv; exact hgen src g hv
      · simp only [hvd, ite_false] at hv; exact hgen v g hv
  | fieldAddr dst src =>
      refine ⟨noEscapeInv_step a T st (.fieldAddr dst src) ⟨hreg, hmem, hleak⟩ hok, ?_⟩
      intro v g hv
      simp only [stepReuse, step, setMap] at hv ⊢
      by_cases hvd : v = dst
      · subst hvd; simp only [ite_true] at hv; exact hgen src g hv
      · simp only [hvd, ite_false] at hv; exact hgen v g hv
  | store addr val =>
      exact ⟨noEscapeInv_step a T st (.store addr val) ⟨hreg, hmem, hleak⟩ hok, hgen⟩
  | load dst addr =>
      refine ⟨noEscapeInv_step a T st (.load dst addr) ⟨hreg, hmem, hleak⟩ hok, ?_⟩
      intro v g hv
      simp only [stepReuse, step, setMap] at hv ⊢
      by_cases hvd : v = dst
      · subst hvd
        simp only [ite_true] at hv
        have ha : hasAlloc a (st.mem addr) := by rw [hv]; trivial
        exact False.elim (hmem addr ha)
      · simp only [hvd, ite_false] at hv
        exact hgen v g hv
  | sink src =>
      exact ⟨noEscapeInv_step a T st (.sink src) ⟨hreg, hmem, hleak⟩ hok, hgen⟩
  | callNoEscape dst src =>
      refine ⟨noEscapeInv_step a T st (.callNoEscape dst src) ⟨hreg, hmem, hleak⟩ hok, ?_⟩
      intro v g hv
      simp only [stepReuse, step, setMap] at hv ⊢
      by_cases hvd : v = dst
      · subst hvd; simp at hv
      · simp only [hvd, ite_false] at hv; exact hgen v g hv
  | callEscape src =>
      exact ⟨noEscapeInv_step a T st (.callEscape src) ⟨hreg, hmem, hleak⟩ hok, hgen⟩

def runReuse (a : AllocId) (T : Var → Bool) (st : State) : List Instr → State
  | [] => st
  | i :: is => runReuse a T (stepReuse a T st i) is

/-- Cycle soundness: with loop-header SSA dominance clearing old tainted defs,
    no register ever references a stale generation of reused slot `a`. -/
theorem slot_reuse_cycle_sound (a : AllocId) (T : Var → Bool) (prog : List Instr)
    (hok : ∀ ins ∈ prog, instrOK a T ins) :
    CurrentGenInv a T (runReuse a T State.init prog) := by
  have initInv : CurrentGenInv a T State.init :=
    ⟨noEscapeInv_init a T, by intro v g hv; simp [State.init] at hv⟩
  have go : ∀ st (ps : List Instr), CurrentGenInv a T st →
      (∀ ins ∈ ps, instrOK a T ins) → CurrentGenInv a T (runReuse a T st ps) := by
    intro st ps
    induction ps generalizing st with
    | nil => intro h _; exact h
    | cons i is ih =>
        intro h hall
        exact ih (stepReuse a T st i)
          (slot_reuse_step_preserves a T st i h (hall i List.mem_cons_self))
          (fun ins hm => hall ins (List.mem_cons_of_mem i hm))
  exact go State.init prog initInv hok

/-- Negative counterexample: WITHOUT the cycle-dominance condition (`step` instead of
    `stepReuse`), copying `r0` to `r1` in iteration 1 and re-allocating `a` into `r0`
    in iteration 2 leaves `r1` pointing to stale generation `1` while `gen a = 2`. -/
theorem slot_reuse_stale_counterexample :
    let prog : List Instr := [.alloc 0 1, .copy 1 0, .alloc 0 1]
    let st := run State.init prog
    st.regs 1 = some (1, 1) ∧ st.gen 1 = 2 ∧ (1 : Nat) ≠ 2 := by
  decide

/-! ### Cross-Suspend Native-Stack Soundness (Stage 4 `escape/suspend.go` & Stage 5 `coro/promote.go`) -/

inductive SuspendInstr where
  | base    (ins : Instr)
  | suspend (live : List Var)
  deriving Repr, DecidableEq

structure SuspendState where
  base     : State
  dangling : Bool

def SuspendState.init : SuspendState :=
  { base := State.init, dangling := false }

/-- Executing `suspend live` tears down the native OS stack frame for any
    native-stack allocation `a` that is still live in a register across the
    suspend point (recording `dangling = true`). -/
def stepSuspend (a : AllocId) (st : SuspendState) : SuspendInstr → SuspendState
  | .base ins =>
      { st with base := step st.base ins }
  | .suspend live =>
      let hasLiveA := live.any fun v =>
        match st.base.regs v with
        | some (id, _) => decide (id = a)
        | none => false
      { st with dangling := st.dangling || hasLiveA }

def runSuspend (a : AllocId) (st : SuspendState) : List SuspendInstr → SuspendState
  | [] => st
  | i :: is => runSuspend a (stepSuspend a st i) is

/-- Static certificate for keeping allocation `a` on the native OS stack across
    a suspending function: every base op satisfies `instrOK a T`, AND no variable
    live across any `suspend` site belongs to `a`'s taint closure `T`. -/
def suspendInstrOK (a : AllocId) (T : Var → Bool) : SuspendInstr → Prop
  | .base ins => instrOK a T ins
  | .suspend live => ∀ v ∈ live, T v = false

def NoDanglingStackInv (a : AllocId) (T : Var → Bool) (st : SuspendState) : Prop :=
  NoEscapeInv a T st.base ∧ st.dangling = false

theorem cross_suspend_step_preserves (a : AllocId) (T : Var → Bool) (st : SuspendState)
    (ins : SuspendInstr) (hinv : NoDanglingStackInv a T st) (hok : suspendInstrOK a T ins) :
    NoDanglingStackInv a T (stepSuspend a st ins) := by
  rcases hinv with ⟨hbase, hdang⟩
  cases ins with
  | base b =>
      exact ⟨noEscapeInv_step a T st.base b hbase hok, hdang⟩
  | suspend live =>
      refine ⟨hbase, ?_⟩
      simp only [stepSuspend, hdang, Bool.false_or]
      cases h : (live.any fun v =>
        match st.base.regs v with
        | some (id, _) => decide (id = a)
        | none => false) with
      | false => rfl
      | true =>
          rw [List.any_eq_true] at h
          rcases h with ⟨v, hvmem, hvdec⟩
          cases hreg : st.base.regs v with
          | none => simp [hreg] at hvdec
          | some p =>
              rcases p with ⟨id, g⟩
              simp [hreg] at hvdec
              subst hvdec
              have ha : hasAlloc id (st.base.regs v) := by rw [hreg]; trivial
              have ht := hbase.1 v ha
              have hf := hok v hvmem
              rw [hf] at ht
              cases ht

/-- Soundness of Stage 4/5 cross-suspend native-stack eligibility: if every
    instruction satisfies `suspendInstrOK a T` (so any allocation live across a
    suspend point was promoted to heap instead), no reachable state leaks `a` or
    leaves a dangling native-stack pointer across suspension. -/
theorem cross_suspend_stack_sound (a : AllocId) (T : Var → Bool) (prog : List SuspendInstr)
    (hok : ∀ ins ∈ prog, suspendInstrOK a T ins) :
    NoDanglingStackInv a T (runSuspend a SuspendState.init prog) := by
  have initInv : NoDanglingStackInv a T SuspendState.init := ⟨noEscapeInv_init a T, rfl⟩
  have go : ∀ st (ps : List SuspendInstr), NoDanglingStackInv a T st →
      (∀ ins ∈ ps, suspendInstrOK a T ins) → NoDanglingStackInv a T (runSuspend a st ps) := by
    intro st ps
    induction ps generalizing st with
    | nil => intro h _; exact h
    | cons i is ih =>
        intro h hall
        exact ih (stepSuspend a st i)
          (cross_suspend_step_preserves a T st i h (hall i List.mem_cons_self))
          (fun ins hm => hall ins (List.mem_cons_of_mem i hm))
  exact go SuspendState.init prog initInv hok

/-- Negative counterexample: keeping native-stack allocation `1` live in `r0`
    across `suspend [0]` produces `dangling = true`. -/
theorem cross_suspend_dangling_counterexample :
    let prog : List SuspendInstr := [.base (.alloc 0 1), .suspend [0]]
    (runSuspend 1 SuspendState.init prog).dangling = true := by
  decide

#print axioms no_escape_sound
#print axioms slot_reuse_cycle_sound
#print axioms slot_reuse_stale_counterexample
#print axioms cross_suspend_stack_sound
#print axioms cross_suspend_dangling_counterexample

end LLGoNewGen.Escape
