/-
CGUSharding.lean — LLGo NewGen Formal Verification (Group 2 / Stage 7 `internal/lir`)

Target package/rule:
  internal/lir/shard.go & internal/lir/hash.go: Deterministic hybrid CGU sharding
  (`ShardCGU`), atomic `F` / `F$resume` coroutine pair co-location, cross-shard
  `LinkInternal`/`LinkPrivate` visibility promotion (`LinkExternal + VisHidden`),
  cross-shard `LinkOnceODR` promotion (`LinkWeakODR`, preventing LLVM GlobalDCE
  from discarding unreferenced-in-shard definitions while preserving ODR semantics),
  per-shard `DebugInfo` filtering/hashing, and per-shard warm-edit isolation.

Model & assumptions:
  A verified package CGU defines a finite list of unique symbols `defs : List Sym`
  (functions + globals), each with an initial `Linkage` (`external`, `internal`,
  `priv`, `onceODR`, `weak`, `weakODR`), assigned by a deterministic total shard
  map `owner : Sym -> ShardId`.
  Cross-shard symbol references are given by `refs : List (ShardId x Sym)` (from
  `OpCall`, `OpSymAddr`, `OpLandingPad`, or `Global.Relocs`).
  - `isExternallyLinkable` rejects `internal`, `priv`, and `onceODR` (since
    `linkonce_odr` definitions are discardable by LLVM GlobalDCE when unreferenced
    within their owning shard) and accepts `external`, `weak`, and `weakODR`.
  - `promoteLinkage` upgrades `internal`/`priv` symbols referenced from any shard
    `s != owner sym` to `external` (hidden visibility) and `onceODR` symbols
    referenced cross-shard to `weakODR` (preserving source visibility), leaving
    intra-shard-only and already-linkable symbols untouched.
  - A coroutine pair `(f, fres)` is co-located when `owner f = owner fres` and `fres`
    is referenced only from `owner f` (never cross-shard).
  - A shard digest `shardHash` hashes only symbols and filtered `DebugInfo` belonging
    to shard `s` (via body hash map `bodyHash : Sym → Hash`).

Proved theorems:
  1. `shard_partition_exact`: Grouping `defs` by `owner` partitions `defs` so EVERY
     defined symbol appears in its unique owner shard `owner sym` and in NO other shard
     (zero dropped definitions, zero duplicate definitions).
  2. `cross_shard_ref_linkable`: After `promoteLinkage`, EVERY cross-shard reference
     `(s, sym) in refs` with `s != owner sym` targets a non-discardable, externally
     linkable symbol (`isExternallyLinkable = true`, never `internal`, `priv`, or
     `onceODR`).
  3. `coro_pair_colocated_preserves_internal`: When `F$resume` is co-located with `F`
     (`owner fres = owner f`) and referenced only within `owner f`, `promoteLinkage`
     preserves `Linkage.internal` (zero visibility promotion).
  4. `single_func_edit_isolated`: Changing `bodyHash` for a single symbol `edited` leaves
     `shardHash` identical for EVERY shard `s ≠ owner edited` (other hash buckets,
     `#data`, and `#solo` huge-function shards remain cache hits).
  5. `unpromoted_internal_cross_ref_invalid`: Negative counterexample proving that
     skipping promotion for a cross-shard reference to `Linkage.internal` violates
     linkability.
  6. `split_coro_pair_forces_promotion`: Negative counterexample proving that placing
     `F` and `F$resume` in distinct shards breaks `Linkage.internal` preservation.

Tie to code:
  Mirrors `internal/lir/shard.go` (`ShardCGU`) and `internal/lir/hash.go` (`ComputeHash`);
  real `*lir.CGU` shard outputs and negative mutants are verified independently in
  `internal/lir/shard_formal_test.go`.
-/

namespace LLGoNewGen.CGUSharding

abbrev Sym := Nat
abbrev ShardId := Nat
abbrev Hash := Nat

inductive Linkage where
  | external
  | internal
  | priv
  | onceODR
  | weak
  | weakODR
  deriving Repr, DecidableEq

def isExternallyLinkable : Linkage → Bool
  | .external => true
  | .onceODR  => false
  | .weak     => true
  | .weakODR  => true
  | .internal => false
  | .priv     => false

def isCrossShardRef (owner : Sym → ShardId) (refs : List (ShardId × Sym)) (sym : Sym) : Bool :=
  refs.any fun r => decide (r.2 = sym ∧ r.1 ≠ owner sym)

def promoteLinkage (owner : Sym → ShardId) (refs : List (ShardId × Sym))
    (initLink : Sym → Linkage) (sym : Sym) : Linkage :=
  if isCrossShardRef owner refs sym then
    match initLink sym with
    | .internal => .external
    | .priv     => .external
    | .onceODR  => .weakODR
    | other     => other
  else
    initLink sym

/-- Symbols owned by shard `s` under partition `owner`. -/
def shardDefs (owner : Sym → ShardId) (defs : List Sym) (s : ShardId) : List Sym :=
  defs.filter fun sym => decide (owner sym = s)

/-- Theorem 1: Every defined symbol belongs to its unique shard `owner sym`
    and to NO other shard (exact disjoint complete partition). -/
theorem shard_partition_exact (owner : Sym → ShardId) (defs : List Sym) (sym : Sym)
    (hdef : sym ∈ defs) :
    sym ∈ shardDefs owner defs (owner sym) ∧
    (∀ s, s ≠ owner sym → sym ∉ shardDefs owner defs s) := by
  constructor
  · unfold shardDefs
    rw [List.mem_filter]
    exact ⟨hdef, by simp⟩
  · intro s hne hmem
    unfold shardDefs at hmem
    rw [List.mem_filter] at hmem
    have heq : owner sym = s := of_decide_eq_true hmem.2
    exact hne heq.symm

/-- Theorem 2: Every cross-shard reference resolves to a non-discardable,
    externally linkable symbol after `promoteLinkage` (internal/priv promote to
    external and onceODR promotes to weakODR). -/
theorem cross_shard_ref_linkable (owner : Sym → ShardId) (refs : List (ShardId × Sym))
    (initLink : Sym → Linkage) (s : ShardId) (sym : Sym)
    (href : (s, sym) ∈ refs) (hcross : s ≠ owner sym) :
    isExternallyLinkable (promoteLinkage owner refs initLink sym) = true := by
  have hflag : isCrossShardRef owner refs sym = true := by
    unfold isCrossShardRef
    rw [List.any_eq_true]
    exact ⟨(s, sym), href, by simp [hcross]⟩
  unfold promoteLinkage
  simp only [hflag, ite_true]
  cases initLink sym <;> rfl

/-- Theorem 3: Co-locating `fres` (`F$resume`) in `owner f` with no external
    cross-shard reference preserves `Linkage.internal` untouched. -/
theorem coro_pair_colocated_preserves_internal (owner : Sym → ShardId)
    (refs : List (ShardId × Sym)) (initLink : Sym → Linkage) (f fres : Sym)
    (hcoloc : owner fres = owner f)
    (hinit : initLink fres = .internal)
    (hlocalOnly : ∀ r ∈ refs, r.2 = fres → r.1 = owner f) :
    promoteLinkage owner refs initLink fres = .internal := by
  have hnoCross : isCrossShardRef owner refs fres = false := by
    cases h : isCrossShardRef owner refs fres with
    | false => rfl
    | true =>
        unfold isCrossShardRef at h
        rw [List.any_eq_true] at h
        rcases h with ⟨r, hrmem, hrdec⟩
        have hpair : r.2 = fres ∧ r.1 ≠ owner fres := of_decide_eq_true hrdec
        have hr1 := hlocalOnly r hrmem hpair.1
        rw [hcoloc] at hpair
        exact False.elim (hpair.2 hr1)
  unfold promoteLinkage
  rw [hnoCross]
  exact hinit

/-- Content list of `(sym, bodyHash sym)` hashed into shard `s`. -/
def shardDigestInputs (owner : Sym → ShardId) (defs : List Sym)
    (bodyHash : Sym → Hash) (s : ShardId) : List (Sym × Hash) :=
  (shardDefs owner defs s).map fun sym => (sym, bodyHash sym)

/-- Theorem 4: Editing `bodyHash` for a single symbol `edited` leaves every
    other shard `s ≠ owner edited` with identical digest inputs (cache hit). -/
theorem single_func_edit_isolated (owner : Sym → ShardId) (defs : List Sym)
    (h1 h2 : Sym → Hash) (edited : Sym)
    (hdiff : ∀ sym, sym ≠ edited → h1 sym = h2 sym)
    (s : ShardId) (hne : s ≠ owner edited) :
    shardDigestInputs owner defs h1 s = shardDigestInputs owner defs h2 s := by
  unfold shardDigestInputs
  apply List.map_congr_left
  intro sym hmem
  have hown : owner sym = s := by
    unfold shardDefs at hmem
    rw [List.mem_filter] at hmem
    exact of_decide_eq_true hmem.2
  have hsymNe : sym ≠ edited := by
    intro heq
    subst heq
    exact hne hown.symm
  rw [hdiff sym hsymNe]

/-- Mutant 1 (negative counterexample): Failing to promote `Linkage.internal`
    leaves a cross-shard reference un-linkable (`isExternallyLinkable = false`). -/
theorem unpromoted_internal_cross_ref_invalid :
    isExternallyLinkable Linkage.internal = false := by
  decide

/-- Mutant 2 (negative counterexample): Splitting `F` (shard 0) and `F$resume`
    (shard 1) forces `F$resume` to lose `Linkage.internal` under `promoteLinkage`. -/
theorem split_coro_pair_forces_promotion :
    let owner : Sym → ShardId := fun sym => if sym = 0 then 0 else 1
    let refs : List (ShardId × Sym) := [(0, 1)]
    let initLink : Sym → Linkage := fun _ => .internal
    promoteLinkage owner refs initLink 1 ≠ .internal := by
  decide

/-- Mutant 3 (negative counterexample): Failing to promote `Linkage.onceODR`
    leaves a cross-shard reference discardable by LLVM GlobalDCE
    (`isExternallyLinkable = false`). -/
theorem unpromoted_onceODR_cross_ref_invalid :
    isExternallyLinkable Linkage.onceODR = false := by
  decide

/-- Intra-shard-only `Linkage.onceODR` symbols remain `Linkage.onceODR`
    untouched under `promoteLinkage`. -/
theorem intra_shard_onceODR_preserved (owner : Sym → ShardId)
    (refs : List (ShardId × Sym)) (initLink : Sym → Linkage) (sym : Sym)
    (hinit : initLink sym = .onceODR)
    (hlocalOnly : ∀ r ∈ refs, r.2 = sym → r.1 = owner sym) :
    promoteLinkage owner refs initLink sym = .onceODR := by
  have hnoCross : isCrossShardRef owner refs sym = false := by
    cases h : isCrossShardRef owner refs sym with
    | false => rfl
    | true =>
        unfold isCrossShardRef at h
        rw [List.any_eq_true] at h
        rcases h with ⟨r, hrmem, hrdec⟩
        have hpair : r.2 = sym ∧ r.1 ≠ owner sym := of_decide_eq_true hrdec
        have hr1 := hlocalOnly r hrmem hpair.1
        exact False.elim (hpair.2 hr1)
  unfold promoteLinkage
  rw [hnoCross]
  exact hinit

#print axioms shard_partition_exact
#print axioms cross_shard_ref_linkable
#print axioms coro_pair_colocated_preserves_internal
#print axioms single_func_edit_isolated
#print axioms unpromoted_internal_cross_ref_invalid
#print axioms split_coro_pair_forces_promotion
#print axioms unpromoted_onceODR_cross_ref_invalid
#print axioms intra_shard_onceODR_preserved

end LLGoNewGen.CGUSharding
