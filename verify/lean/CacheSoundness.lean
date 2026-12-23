/-
CacheSoundness.lean — LLGo NewGen Formal Verification (Group 2: IPA, Pruning & Cache Reuse)

Target packages/rules:
  internal/ipa (PlanKey, ComputeSliceHash) and internal/dag (ObjectKey, StartupConfig, LinkKey).

Model & assumptions:
  Abstracts the multi-tier compilation cache over a program state `P`:
    - Each compilation stage consumer `eval : P → Out` reads ONLY its declared
      dependency projection `proj : P → View` (dependency completeness assumption:
      `proj p1 = proj p2 → eval p1 = eval p2`).
    - The cache key is `key p = digest (proj p)` where `digest` is treated as the
      trusted collision-free content identity (`Function.Injective digest`).
    - For a shared dependency package `pkg` compiled for two test binaries `t1, t2`,
      `depSlice` depends on `(pkgIR, usedIPAFacts, backendFP)` and does NOT depend on
      `startupFlags` (`UsesArgs`, `UsesEnv`), whereas `startupObj` depends on
      `startupFlags` and `linkKey` commits to the ordered list of all object keys.

Proved theorems:
  1. `cache_reuse_sound`: If `eval` depends only on `proj` and `digest` is injective,
     then `key p1 = key p2 → eval p1 = eval p2`.
  2. `shared_dep_reuse_across_binaries`: Changing ONLY `startupFlags` preserves a shared
     dependency's `ObjectKey` (enabling zero-recompile reuse across `a.test` and `b.test`)
     while invalidating the startup object key and final `LinkKey`.
  3. `plan_hit_local_edit_forces_relink`: Even when `PlanKey` hits (IPA facts unchanged),
     editing a local package body changes its `ObjectKey` and therefore changes `LinkKey`.
  4. `omitted_fact_counterexample`: Omitting an active consumer input (such as
     `PolicyUintptrEscapes` on an inline candidate) allows equal cache keys to map to
     divergent optimizer outputs.

Tie to code:
  Directly mirrors `internal/ipa/ipa.go` (`PlanKey`, `ComputeSliceHash`) and
  `internal/dag/dag.go` (`ObjectKey`, `StartupConfig`, `LinkKey`), cross-tested on real
  APIs in `internal/dag/formal_model_test.go` and `internal/ipa/formal_model_test.go`.
-/

namespace LLGoNewGen.CacheSoundness

/-- Core cache soundness theorem: under a trusted injective digest boundary,
    dependency-complete keying guarantees semantic equivalence on cache hit. -/
theorem cache_reuse_sound
    {Prog View Key Out : Type}
    (proj : Prog → View)
    (digest : View → Key)
    (eval : Prog → Out)
    (hinj : ∀ v1 v2, digest v1 = digest v2 → v1 = v2)
    (hcomplete : ∀ p1 p2, proj p1 = proj p2 → eval p1 = eval p2)
    (p1 p2 : Prog)
    (hhit : digest (proj p1) = digest (proj p2)) :
    eval p1 = eval p2 :=
  hcomplete p1 p2 (hinj (proj p1) (proj p2) hhit)

/-- Structured build state separating shared dependency inputs, startup flags,
    IPA plan facts, and backend fingerprint. -/
structure BuildInputs where
  depBodyHash    : Nat
  depIPAFacts    : Nat
  backendFP      : Nat
  startupUsesArg : Bool
  planFactsHash  : Nat
  deriving DecidableEq, Repr

structure DepObjView where
  depBodyHash : Nat
  depIPAFacts : Nat
  backendFP   : Nat
  deriving DecidableEq, Repr

structure StartupObjView where
  startupUsesArg : Bool
  backendFP      : Nat
  deriving DecidableEq, Repr

structure LinkView where
  depObj     : DepObjView
  startupObj : StartupObjView
  deriving DecidableEq, Repr

def depObjView (b : BuildInputs) : DepObjView :=
  { depBodyHash := b.depBodyHash, depIPAFacts := b.depIPAFacts, backendFP := b.backendFP }

def startupObjView (b : BuildInputs) : StartupObjView :=
  { startupUsesArg := b.startupUsesArg, backendFP := b.backendFP }

def linkView (b : BuildInputs) : LinkView :=
  { depObj := depObjView b, startupObj := startupObjView b }

/-- Changing ONLY startup flags (`UsesArgs`) leaves the shared dependency object
    view identical while changing BOTH the startup object view and the link view. -/
theorem shared_dep_reuse_across_binaries (b : BuildInputs) :
    let b' := { b with startupUsesArg := !b.startupUsesArg }
    depObjView b = depObjView b' ∧
    startupObjView b ≠ startupObjView b' ∧
    linkView b ≠ linkView b' := by
  refine ⟨rfl, ?_, ?_⟩
  · intro h
    have harg : b.startupUsesArg = !b.startupUsesArg := congrArg StartupObjView.startupUsesArg h
    cases hb : b.startupUsesArg <;> simp [hb] at harg
  · intro h
    have hs : startupObjView b = startupObjView { b with startupUsesArg := !b.startupUsesArg } :=
      congrArg LinkView.startupObj h
    have harg : b.startupUsesArg = !b.startupUsesArg := congrArg StartupObjView.startupUsesArg hs
    cases hb : b.startupUsesArg <;> simp [hb] at harg

/-- When IPA `PlanKey` hits (`planFactsHash` and `depIPAFacts` unchanged) but a
    package's local private body changes (`body1 != body2`), both `depObjView`
    and `linkView` MUST invalidate so the linker never reuses the stale binary. -/
theorem plan_hit_local_edit_forces_relink (b : BuildInputs) (newBody : Nat)
    (hne : b.depBodyHash ≠ newBody) :
    let b' := { b with depBodyHash := newBody }
    b.planFactsHash = b'.planFactsHash ∧
    depObjView b ≠ depObjView b' ∧
    linkView b ≠ linkView b' := by
  refine ⟨rfl, ?_, ?_⟩
  · intro h
    exact hne (congrArg DepObjView.depBodyHash h)
  · intro h
    have hd := congrArg LinkView.depObj h
    exact hne (congrArg DepObjView.depBodyHash hd)

/-- Negative counterexample: an incomplete key omitting `policyUintptrEscapes`
    produces identical keys for two callee records that cause the inliner to
    produce different outputs (`inline = true` vs `inline = false`). -/
structure CalleeMeta where
  bodyTextHash         : Nat
  policyUintptrEscapes : Bool
  deriving DecidableEq

def buggyKey (c : CalleeMeta) : Nat := c.bodyTextHash
def inlinerDecision (c : CalleeMeta) : Bool := !c.policyUintptrEscapes

theorem omitted_fact_counterexample :
    ∃ c1 c2 : CalleeMeta,
      buggyKey c1 = buggyKey c2 ∧ inlinerDecision c1 ≠ inlinerDecision c2 := by
  refine ⟨{ bodyTextHash := 42, policyUintptrEscapes := false },
          { bodyTextHash := 42, policyUintptrEscapes := true },
          rfl, ?_⟩
  decide

#print axioms cache_reuse_sound
#print axioms shared_dep_reuse_across_binaries
#print axioms plan_hit_local_edit_forces_relink
#print axioms omitted_fact_counterexample

end LLGoNewGen.CacheSoundness
