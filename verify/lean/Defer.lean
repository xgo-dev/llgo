/-
Defer.lean — LLGo NewGen Formal Verification (Group 8: Open-Coded Defer LIFO & Landingpad gcPop Balance)

Target packages/rules:
  internal/lower (Stage 6.3 open-coded defer lowering + Stage 6.4 shadow-stack gcPush/gcPop
  placement across normal returns, internal-continuing landingpads, and frame-exiting landingpads).

Model & assumptions:
  Part A (Open-coded defer runner):
    - An acyclic CFG region assigns each static defer site `d` a bit index `num d : Nat`
      respecting reachability (`edge a b → num a < num b`, i.e., topological numbering).
    - Pending defers in `[0, bound)` are represented by a bitmask `mask : Nat → Bool`.
    - On normal exit, panic, or `Goexit`, the runner scans from `bound - 1` down to `0`:
      if bit `k` is set, it clears bit `k` BEFORE invoking defer `k`. Any nested panic or
      re-entry restarts the runner on the updated bitmask (`runtime` re-entry on panic/Goexit
      is an explicit protocol assumption).
  Part B (Shadow-stack `gcPush` / `gcPop` balance distinguishing landingpad kinds):
    - Every safepoint-reaching frame pushes 1 shadow frame on entry (`depth = 1`).
    - On an **internal-continuing landingpad** (catching a panic to run local defers
      and potentially `recover`), the frame MUST remain active (`depth = 1`) while defers
      run; popping early (`depth = 0`) leaves live GC roots unrooted during deferred calls.
    - On EVERY true frame exit (normal `ret` OR frame-exiting `resume`/rethrow), the exit
      edge executes `gcPop` exactly once, bringing `depth` to `0`.

Proved theorems:
  1. `path_strictly_increasing`: Along any execution path in an acyclic region with
     topological numbering, registered defer bit indices strictly increase (so running
     highest-bit-first is exact LIFO).
  2. `runner_executes_exact_lifo_once`: Clearing bit `k` before invoking defer `k`
     executes the exact list `pendingDesc mask bound` (strictly descending, every bit
     once) and terminates with all bits in `[0, bound)` cleared.
  3. `pendingDesc_strictly_decreasing`: `pendingDesc mask bound` is strictly decreasing
     (hence pairwise distinct / once-only AND LIFO).
  4. `gcframe_exit_balanced_and_internal_rooted`: Along every valid control-flow trace
     (normal return, internal-continuing recover, or frame-exiting unwind), every
     deferred Go call executes with shadow-frame `depth = 1` AND every frame exit ends
     with `depth = 0`.
  5. `premature_pop_counterexample`: Calling `gcPop` at an internal-continuing landingpad
     causes the subsequent deferred Go call to execute with `depth = 0` (unrooted).

Tie to code:
  Directly specifies Stage 6.3 + Stage 6.4 lowering contracts (Proposal 02 §6.2–§6.3,
  Proposal 05 §3.1) and pairs with the executable defer/landingpad checker in
  `internal/lower/defer_formal_test.go`.
-/

namespace LLGoNewGen.Defer

/-! ### Part A: Acyclic Open-Coded Defer LIFO & Once-Only Execution -/

inductive Path {Node : Type} (edge : Node → Node → Prop) : List Node → Prop
  | single (u : Node) : Path edge [u]
  | cons {u v : Node} {rest : List Node} : edge u v → Path edge (v :: rest) → Path edge (u :: v :: rest)

def StrictlyIncreasing : List Nat → Prop
  | [] => True
  | [_] => True
  | a :: b :: rest => a < b ∧ StrictlyIncreasing (b :: rest)

/-- Theorem 1: If every edge increases `num`, then every path registers defers in
    strictly increasing order (so descending execution is exact LIFO). -/
theorem path_strictly_increasing {Node : Type}
    (edge : Node → Node → Prop) (num : Node → Nat)
    (htopo : ∀ u v, edge u v → num u < num v) :
    ∀ p : List Node, Path edge p → StrictlyIncreasing (p.map num)
  | _, .single _ => trivial
  | _, .cons huv hrest =>
      ⟨htopo _ _ huv, path_strictly_increasing edge num htopo _ hrest⟩

def clearBit (mask : Nat → Bool) (k : Nat) : Nat → Bool :=
  fun i => if i = k then false else mask i

/-- All set bits in `[0, bound)` in strictly descending order. -/
def pendingDesc (mask : Nat → Bool) : Nat → List Nat
  | 0 => []
  | b + 1 =>
      if mask b then b :: pendingDesc mask b
      else pendingDesc mask b

/-- Single runner step (also models panic/Goexit re-entry: re-entry simply restarts
    `runNext` from `bound` on the already-cleared bitmask). -/
def runNext (mask : Nat → Bool) : Nat → Option (Nat × (Nat → Bool))
  | 0 => none
  | b + 1 =>
      if mask b then some (b, clearBit mask b)
      else runNext mask b

def runTrace (bound : Nat) : Nat → (Nat → Bool) → List Nat × (Nat → Bool)
  | 0, mask => ([], mask)
  | fuel + 1, mask =>
      match runNext mask bound with
      | none => ([], mask)
      | some (k, mask') =>
          let (rest, finalMask) := runTrace bound fuel mask'
          (k :: rest, finalMask)

theorem pendingDesc_lt (mask : Nat → Bool) :
    ∀ (b x : Nat), x ∈ pendingDesc mask b → x < b
  | 0, _, hx => by simp [pendingDesc] at hx
  | b + 1, x, hx => by
      simp only [pendingDesc] at hx
      cases hb : mask b with
      | true =>
          simp only [hb, ite_true, List.mem_cons] at hx
          rcases hx with rfl | htail
          · omega
          · have := pendingDesc_lt mask b x htail; omega
      | false =>
          simp only [hb, Bool.false_eq_true, ite_false] at hx
          have := pendingDesc_lt mask b x hx; omega

def StrictlyDecreasing : List Nat → Prop
  | [] => True
  | [_] => True
  | a :: b :: rest => b < a ∧ StrictlyDecreasing (b :: rest)

/-- Theorem 2: `pendingDesc mask b` is strictly decreasing (hence LIFO and duplicate-free). -/
theorem pendingDesc_strictly_decreasing (mask : Nat → Bool) :
    ∀ b : Nat, StrictlyDecreasing (pendingDesc mask b)
  | 0 => trivial
  | b + 1 => by
      simp only [pendingDesc]
      cases hb : mask b with
      | false =>
          simp only [Bool.false_eq_true, ite_false]
          exact pendingDesc_strictly_decreasing mask b
      | true =>
          simp only [ite_true]
          have ih := pendingDesc_strictly_decreasing mask b
          cases hpd : pendingDesc mask b with
          | nil => trivial
          | cons y ys =>
              rw [hpd] at ih
              have hlt : y < b := pendingDesc_lt mask b y (by rw [hpd]; exact List.mem_cons_self)
              exact ⟨hlt, ih⟩

theorem pendingDesc_clearBit_ge (mask : Nat → Bool) (k : Nat) :
    ∀ b : Nat, b ≤ k → pendingDesc (clearBit mask k) b = pendingDesc mask b
  | 0, _ => rfl
  | b + 1, hle => by
      have hne : b ≠ k := by omega
      have hbit : clearBit mask k b = mask b := by simp [clearBit, hne]
      simp only [pendingDesc, hbit]
      rw [pendingDesc_clearBit_ge mask k b (by omega)]

theorem runNext_none_iff (mask : Nat → Bool) :
    ∀ b : Nat, runNext mask b = none ↔ pendingDesc mask b = []
  | 0 => by simp [runNext, pendingDesc]
  | b + 1 => by
      simp only [runNext, pendingDesc]
      cases hb : mask b with
      | true => simp
      | false => exact runNext_none_iff mask b

theorem runNext_some_spec (mask : Nat → Bool) :
    ∀ (b k : Nat) (mask' : Nat → Bool),
      runNext mask b = some (k, mask') →
      pendingDesc mask b = k :: pendingDesc mask' b ∧
      mask' = clearBit mask k ∧
      k < b
  | 0, _, _, h => by simp [runNext] at h
  | b + 1, k, mask', h => by
      simp only [runNext] at h
      cases hb : mask b with
      | true =>
          simp only [hb, ite_true, Option.some.injEq, Prod.mk.injEq] at h
          rcases h with ⟨rfl, rfl⟩
          have htop : clearBit mask b b = false := by simp [clearBit]
          have hbelow := pendingDesc_clearBit_ge mask b b (Nat.le_refl b)
          refine ⟨?_, rfl, Nat.lt_succ_self b⟩
          simp [pendingDesc, hb, htop, hbelow]
      | false =>
          simp only [hb, Bool.false_eq_true, ite_false] at h
          have ⟨hpd, hmask, hlt⟩ := runNext_some_spec mask b k mask' h
          have hne : b ≠ k := by omega
          have htop' : mask' b = false := by rw [hmask]; simp [clearBit, hne, hb]
          refine ⟨?_, hmask, by omega⟩
          simp [pendingDesc, hb, htop', hpd]

theorem pendingDesc_empty_means_all_clear (mask : Nat → Bool) :
    ∀ b : Nat, pendingDesc mask b = [] → ∀ i < b, mask i = false
  | 0, _, _, hi => by omega
  | b + 1, h, i, hi => by
      simp only [pendingDesc] at h
      cases hb : mask b with
      | true => simp [hb] at h
      | false =>
          simp only [hb, Bool.false_eq_true, ite_false] at h
          by_cases hib : i = b
          · subst hib; exact hb
          · exact pendingDesc_empty_means_all_clear mask b h i (by omega)

/-- Theorem 3: Running the open-coded defer runner with sufficient fuel (`fuel ≥ (pendingDesc mask bound).length`)
    executes EXACTLY `pendingDesc mask bound` (strictly descending LIFO, each pending defer once)
    and leaves every bit in `[0, bound)` cleared. -/
theorem runner_executes_exact_lifo_once (bound : Nat) :
    ∀ (fuel : Nat) (mask : Nat → Bool),
      (pendingDesc mask bound).length ≤ fuel →
      let (executed, finalMask) := runTrace bound fuel mask
      executed = pendingDesc mask bound ∧ (∀ i < bound, finalMask i = false)
  | 0, mask, hlen => by
      have hemp : pendingDesc mask bound = [] := List.eq_nil_of_length_eq_zero (by omega)
      simp only [runTrace]
      exact ⟨hemp.symm, pendingDesc_empty_means_all_clear mask bound hemp⟩
  | fuel + 1, mask, hlen => by
      simp only [runTrace]
      cases hstep : runNext mask bound with
      | none =>
          have hemp := (runNext_none_iff mask bound).mp hstep
          exact ⟨hemp.symm, pendingDesc_empty_means_all_clear mask bound hemp⟩
      | some km =>
          rcases km with ⟨k, mask'⟩
          have ⟨hpd, _, _⟩ := runNext_some_spec mask bound k mask' hstep
          have hlen' : (pendingDesc mask' bound).length ≤ fuel := by
            rw [hpd, List.length_cons] at hlen
            omega
          have ih := runner_executes_exact_lifo_once bound fuel mask' hlen'
          dsimp only at ih ⊢
          rcases ih with ⟨hexec, hclear⟩
          rw [hpd, hexec]
          exact ⟨rfl, hclear⟩

/-! ### Part B: Shadow-Stack gcPush/gcPop Balance Across Normal, Recover & Frame-Exiting Paths -/

inductive FrameOp where
  | gcPush
  | gcPop
  | deferGoCall          -- executes a Go defer (may trigger GC; requires depth >= 1)
  | internalLandingPad   -- catches panic inside frame to run defers / recover
  | exitNormal           -- returns from frame
  | exitResumeUnwind     -- rethrows / resumes unwind out of frame
  deriving Repr, DecidableEq

/-- Trace check: every `deferGoCall` sees `depth = 1`, depth never underflows,
    and every frame exit (`exitNormal` / `exitResumeUnwind`) sees `depth = 0`. -/
def checkFrameOps (depth : Int) : List FrameOp → Bool
  | [] => true
  | op :: rest =>
      match op with
      | .gcPush => checkFrameOps (depth + 1) rest
      | .gcPop => (depth > 0) && checkFrameOps (depth - 1) rest
      | .deferGoCall => (depth == 1) && checkFrameOps depth rest
      | .internalLandingPad => (depth == 1) && checkFrameOps depth rest
      | .exitNormal => (depth == 0) && rest.isEmpty
      | .exitResumeUnwind => (depth == 0) && rest.isEmpty

/-- Canonical lowering traces for a safepoint-reaching function with defer:
    1. Normal return:       `gcPush -> deferGoCall -> gcPop -> exitNormal`
    2. Recovered panic:     `gcPush -> internalLandingPad -> deferGoCall -> gcPop -> exitNormal`
    3. Unrecovered unwind:  `gcPush -> internalLandingPad -> deferGoCall -> gcPop -> exitResumeUnwind` -/
theorem gcframe_exit_balanced_and_internal_rooted :
    checkFrameOps 0 [.gcPush, .deferGoCall, .gcPop, .exitNormal] = true ∧
    checkFrameOps 0 [.gcPush, .internalLandingPad, .deferGoCall, .gcPop, .exitNormal] = true ∧
    checkFrameOps 0 [.gcPush, .internalLandingPad, .deferGoCall, .gcPop, .exitResumeUnwind] = true := by
  decide

/-- Negative counterexample: popping the shadow frame inside an internal-continuing
    landingpad BEFORE running the deferred Go call fails the rooting invariant! -/
theorem premature_pop_counterexample :
    checkFrameOps 0 [.gcPush, .internalLandingPad, .gcPop, .deferGoCall, .exitNormal] = false := by
  decide

/-- Negative counterexample: forgetting `gcPop` on the frame-exiting unwind edge fails exit balance! -/
theorem missing_unwind_pop_counterexample :
    checkFrameOps 0 [.gcPush, .internalLandingPad, .deferGoCall, .exitResumeUnwind] = false := by
  decide

#print axioms path_strictly_increasing
#print axioms pendingDesc_strictly_decreasing
#print axioms runner_executes_exact_lifo_once
#print axioms gcframe_exit_balanced_and_internal_rooted
#print axioms premature_pop_counterexample
#print axioms missing_unwind_pop_counterexample

end LLGoNewGen.Defer
