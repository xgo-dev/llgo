/-
CFenceEpoch.lean — LLGo NewGen Formal Verification (Group 5: Per-Site CFence Epoch & Wraparound)

Target package/rule:
  Proposal 05 §3.2 (`__llgo_cfence_safe_token` + per-call-site 4-byte epoch token).

Model & assumptions:
  Global epoch `tok : UInt32` starts at `1` and increments by `+2` whenever an unsafe
  DSO/archive is loaded (`dlopen` / late registration), saturating permanently at
  `SATURATED = 0xFFFF_FFFF` (so `tok` NEVER wraps around to `1`!).
    - Uninitialized site sentinel: `UNINIT = 0`.
    - Active safe epochs: odd values `tok` with `tok % 2 = 1` and `tok < 0xFFFF_FFFF`
      (i.e. `1, 3, 5, ..., 0xFFFF_FFFD`).
    - Corresponding cached fenced token: `fencedTok(tok) = tok + 1` (always even,
      strictly in `[2, 0xFFFF_FFFE]` — NEVER colliding with `UNINIT = 0`!).
    - Fast-path guard at a call site with cached `site : UInt32`:
        `takeFastPath site tok := (tok != SATURATED) && (site == tok)`
    - Monotonic advance on unsafe load:
        `advanceEpoch tok := if tok < 0xFFFF_FFFD then tok + 2 else SATURATED`

Proved theorems:
  1. `fenced_never_zero`: For every active odd epoch `tok`, `tok + 1 ≠ 0` (eliminates
     the 4-byte `tok + 1 == 0` sentinel collision).
  2. `safe_and_fenced_disjoint`: No active safe token equals any active fenced token.
  3. `advanceEpoch_strictly_increases_or_saturates`: `advanceEpoch` preserves oddness
     and either strictly increases `tok` without wrapping or enters `SATURATED`.
  4. `stale_site_never_fastpath`: Any site cached at an older epoch `s < tok` (before
     an unsafe DSO load bumped the epoch) NEVER takes the fast path (`takeFastPath s tok = false`).
  5. `saturated_always_fenced`: Once `tok = SATURATED`, NO site value can ever take
     the fast path (`∀ site, takeFastPath site SATURATED = false`).
  6. `naive_wrap_counterexample`: Without saturating below `0xFFFF_FFFF`, `UInt32`
     arithmetic yields `(0xFFFF_FFFF : UInt32) + 1 = 0` (colliding with `UNINIT`) and
     `(0xFFFF_FFFF : UInt32) + 2 = 1` (falsely re-enabling stale epoch-1 safe sites).

Tie to code:
  Directly specifies the 4-byte token encoding & saturation rule in Proposal 05 §3.2
  and is cross-checked by the concurrent interleaving BFS model in
  `internal/lower/cfence_model_test.go`.
-/

namespace LLGoNewGen.CFenceEpoch

def UNINIT : UInt32 := 0
def SATURATED : UInt32 := 0xFFFF_FFFF
def MAX_ACTIVE_ODD : UInt32 := 0xFFFF_FFFD

def IsActiveEpoch (tok : UInt32) : Prop :=
  tok.toNat % 2 = 1 ∧ tok.toNat ≤ MAX_ACTIVE_ODD.toNat

def IsValidEpoch (tok : UInt32) : Prop :=
  IsActiveEpoch tok ∨ tok = SATURATED

def fencedTok (tok : UInt32) : UInt32 := tok + 1

def takeFastPath (site tok : UInt32) : Bool :=
  (tok != SATURATED) && (site == tok)

def advanceEpoch (tok : UInt32) : UInt32 :=
  if tok.toNat < MAX_ACTIVE_ODD.toNat then tok + 2 else SATURATED

/-- Theorem 1: For every active epoch, `fencedTok tok = tok + 1` NEVER collides
    with the uninitialized sentinel `0`. -/
theorem fenced_never_zero (tok : UInt32) (h : IsActiveEpoch tok) :
    fencedTok tok ≠ UNINIT := by
  intro heq
  have h1 : (tok + 1).toNat = (0 : UInt32).toNat := congrArg UInt32.toNat heq
  have hlt : tok.toNat + 1 < UInt32.size := by
    have := h.2
    simp only [MAX_ACTIVE_ODD, UInt32.toNat_ofNat, UInt32.size] at this ⊢
    omega
  rw [UInt32.toNat_add, UInt32.toNat_ofNat] at h1
  simp only [UInt32.toNat_ofNat] at h1
  have hmod : (tok.toNat + 1) % UInt32.size = tok.toNat + 1 := Nat.mod_eq_of_lt hlt
  rw [hmod] at h1
  omega

/-- Theorem 2: Active safe tokens (odd) and active fenced tokens (even) are disjoint. -/
theorem safe_and_fenced_disjoint (t1 t2 : UInt32)
    (h1 : IsActiveEpoch t1) (h2 : IsActiveEpoch t2) :
    t1 ≠ fencedTok t2 := by
  intro heq
  have hn : t1.toNat = (t2 + 1).toNat := congrArg UInt32.toNat heq
  have hlt : t2.toNat + 1 < UInt32.size := by
    have := h2.2
    simp only [MAX_ACTIVE_ODD, UInt32.toNat_ofNat, UInt32.size] at this ⊢
    omega
  rw [UInt32.toNat_add, UInt32.toNat_ofNat, Nat.mod_eq_of_lt hlt] at hn
  have hm1 := h1.1
  have hm2 := h2.1
  omega

/-- Theorem 3: `advanceEpoch` preserves `IsValidEpoch` and strictly advances
    (or enters `SATURATED`) with zero wraparound. -/
theorem advanceEpoch_valid_and_monotone (tok : UInt32) (h : IsValidEpoch tok) :
    IsValidEpoch (advanceEpoch tok) ∧
    (advanceEpoch tok = SATURATED ∨ tok.toNat < (advanceEpoch tok).toNat) := by
  unfold advanceEpoch
  by_cases hlt : tok.toNat < MAX_ACTIVE_ODD.toNat
  · simp only [hlt, ite_true]
    have hact : IsActiveEpoch tok := by
      rcases h with ha | rfl
      · exact ha
      · simp only [SATURATED, MAX_ACTIVE_ODD, UInt32.toNat_ofNat] at hlt; omega
    have hsum : tok.toNat + 2 < UInt32.size := by
      simp only [MAX_ACTIVE_ODD, UInt32.toNat_ofNat, UInt32.size] at hlt ⊢
      omega
    have hnat : (tok + 2).toNat = tok.toNat + 2 := by
      rw [UInt32.toNat_add, UInt32.toNat_ofNat]
      exact Nat.mod_eq_of_lt hsum
    have hodd : (tok + 2).toNat % 2 = 1 := by
      rw [hnat]; have := hact.1; omega
    have hle : (tok + 2).toNat ≤ MAX_ACTIVE_ODD.toNat := by
      rw [hnat]
      have ho := hact.1
      simp only [MAX_ACTIVE_ODD, UInt32.toNat_ofNat] at hlt ⊢
      omega
    exact ⟨Or.inl ⟨hodd, hle⟩, Or.inr (by rw [hnat]; omega)⟩
  · simp [hlt, IsValidEpoch]

/-- Theorem 4: Any site cached at an older epoch `site < tok` NEVER takes the fast path. -/
theorem stale_site_never_fastpath (site tok : UInt32) (hstale : site.toNat < tok.toNat) :
    takeFastPath site tok = false := by
  unfold takeFastPath
  have hne : (site == tok) = false := by
    cases h : (site == tok) with
    | false => rfl
    | true =>
        have heq : site = tok := beq_iff_eq.mp h
        subst heq
        omega
  simp [hne]

/-- Theorem 5: Once saturated at `0xFFFF_FFFF`, NO site value ever takes the fast path. -/
theorem saturated_always_fenced (site : UInt32) :
    takeFastPath site SATURATED = false := by
  simp [takeFastPath, SATURATED]

/-- Theorem 6 (negative counterexample): Without saturation, 32-bit wraparound at
    `0xFFFF_FFFF` causes BOTH sentinel collision (`tok + 1 = 0`) and stale-epoch
    re-enabling (`tok + 2 = 1`). -/
theorem naive_wrap_counterexample :
    ((0xFFFF_FFFF : UInt32) + 1 = UNINIT) ∧
    ((0xFFFF_FFFF : UInt32) + 2 = (1 : UInt32)) := by
  decide

#print axioms fenced_never_zero
#print axioms safe_and_fenced_disjoint
#print axioms advanceEpoch_valid_and_monotone
#print axioms stale_site_never_fastpath
#print axioms saturated_always_fenced
#print axioms naive_wrap_counterexample

end LLGoNewGen.CFenceEpoch
