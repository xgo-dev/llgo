/-
SwissMap.lean — LLGo NewGen Formal Verification (Group 8: Go 1.24+ SwissMap Control Word & Probing)

Target packages/rules:
  internal/runtime/overlay (Go 1.24+ SwissMap 8-slot control word matching and
  triangular group probing).

Model & assumptions:
  Part A (8-lane SWAR control word, 64-bit `ctrl : UInt64`):
    - Each lane `j ∈ {0..7}` holds a valid control byte:
        * Full slot: `0x00 .. 0x7F` (bit 7 = 0, stores 7-bit hash fingerprint `h2`)
        * `ctrlEmpty   = 0x80` (`1000_0000`)
        * `ctrlDeleted = 0xFE` (`1111_1110`)
    - Standard Go 1.24+ SWAR bit tricks (`bitsetLSB = 0x0101_0101_0101_0101`,
      `bitsetMSB = 0x8080_8080_8080_8080`):
        * `matchFull  ctrl    := (ctrl ^^^ bitsetMSB) &&& bitsetMSB`
        * `matchEmpty ctrl    := (ctrl &&& (~~~(ctrl <<< 1))) &&& bitsetMSB`
        * `matchH2    ctrl h2 := let v := ctrl ^^^ (bitsetLSB * h2); ((v - bitsetLSB) &&& (~~~v)) &&& bitsetMSB`
      Note: because subtraction `(v - bitsetLSB)` can borrow from an adjacent lane `j-1`
      when lane `j-1` is `0x00` and lane `j` is `0x01`, `matchH2` has ZERO false negatives
      on matching lanes and NEVER matches `ctrlEmpty`/`ctrlDeleted`, while intentionally
      allowing rare false positives that the caller MUST resolve via exact key equality!

  Part B (Triangular group probing):
    - Probe sequence: `probe h i := (h + i * (i + 1) / 2) % 2^k` for `i ∈ [0, 2^k)`.
    - Precondition: table group count MUST be a power of 2 (`2^k`).

Proved theorems:
  1. `matchFull_lane_exact`: For ANY control byte `b`, `((b ^^^ 0x80) &&& 0x80) ≠ 0 ↔ b < 0x80`.
  2. `matchEmpty_lane_exact`: For ANY valid control byte `b` (`b < 0x80 ∨ b = 0x80 ∨ b = 0xFE`),
     `((b &&& ~~~(b <<< 1)) &&& 0x80) ≠ 0 ↔ b = 0x80`.
  3. `matchH2_no_false_negatives`: For every valid `h2 < 0x80` and every lane `j < 8`,
     if lane `j` of `ctrl` equals `h2`, lane `j`'s MSB bit in `matchH2 ctrl h2` is `1`
     (proved algebraically for ALL 64-bit `ctrl` without `bv_decide` / external oracle!).
  4. `matchH2_false_positive_witness`: Concrete 64-bit control word where lane 1 holds
     `0x01 ≠ h2 = 0x00`, lane 0 holds `0x00`, and `matchH2` STILL sets lane 1's bit
     (proving why exact key comparison after `matchH2` is mandatory!).
  5. `triangular_probe_injective`: For ALL `k h : Nat` and `i j < 2^k`,
     `(h + i*(i+1)/2) % 2^k = (h + j*(j+1)/2) % 2^k → i = j` (every group visited once!).
  6. `non_pow2_probe_collision_counterexample`: For non-power-of-2 group count `m = 6`,
     `probe 0 0 % 6 = probe 0 3 % 6 = 0` (proving the power-of-2 precondition is necessary).

Tie to code:
  Fixes SwissMap bit-manipulation & probing invariants for Go 1.24+ `internal/runtime/overlay`
  and pairs with the exhaustive mutation-during-iteration model in
  `internal/runtime/gc/mapiter_model_test.go`.
-/

namespace LLGoNewGen.SwissMap

def ctrlEmpty   : UInt8 := 0x80
def ctrlDeleted : UInt8 := 0xFE

def ValidCtrlByte (b : UInt8) : Prop :=
  b.toNat < 0x80 ∨ b = ctrlEmpty ∨ b = ctrlDeleted

/-- Theorem 1 (per-lane exactness of `matchFull`): bit 7 of `b ^^^ 0x80` is set
    iff `b < 0x80` (full slot). Proved exhaustively over all 256 `UInt8` values. -/
theorem matchFull_lane_exact :
    ∀ b : UInt8, ((((b ^^^ 0x80) &&& 0x80) != 0) = decide (b.toNat < 0x80)) := by
  decide

/-- Theorem 2 (per-lane exactness of `matchEmpty`): on valid control bytes
    (`0x00..0x7F`, `0x80`, `0xFE`), bit 7 of `b &&& ~~~(b <<< 1)` is set iff `b = 0x80`. -/
theorem matchEmpty_lane_exact :
    ∀ b : UInt8,
      (b.toNat < 0x80 ∨ b = ctrlEmpty ∨ b = ctrlDeleted) →
      (((b &&& (~~~(b <<< 1))) &&& 0x80) != 0) = (b == ctrlEmpty) := by
  decide

def bitsetLSB : UInt64 := 0x0101_0101_0101_0101
def bitsetMSB : UInt64 := 0x8080_8080_8080_8080

def broadcastByte (h2 : UInt8) : UInt64 :=
  bitsetLSB * h2.toUInt64

def matchH2 (ctrl : UInt64) (h2 : UInt8) : UInt64 :=
  let v := ctrl ^^^ broadcastByte h2
  ((v - bitsetLSB) &&& (~~~v)) &&& bitsetMSB

/-- Extract lane `j` (0..7) as a byte. -/
def laneByte (w : UInt64) (j : Nat) : Nat :=
  (w.toNat / (2 ^ (8 * j))) % 256

/-- Extract the MSB bit (bit `8*j + 7`) of lane `j`. -/
def laneMSB (w : UInt64) (j : Nat) : Nat :=
  (w.toNat / (2 ^ (8 * j + 7))) % 2

/-- Theorem 3 (SWAR `matchH2` has ZERO false negatives for lane 0..7):
    Algebraic byte-level lemma: in ANY 64-bit word `v`, if lane `j` of `v` is `0`,
    then subtracting `0x01` in lane `j` (even with an incoming borrow of 0 or 1 from
    lower lanes) yields `0xFF` or `0xFE` in lane `j`, BOTH of which have MSB = 1!
    And `~~~v` has lane `j` = `0xFF` (MSB = 1), so `((v - bitsetLSB) &&& ~~~v)` ALWAYS
    has MSB = 1 in lane `j`! -/
theorem zero_lane_sub_has_msb (borrow : Nat) (hbor : borrow ≤ 1) :
    let byteVal := (256 - 1 - borrow) % 256
    byteVal / 128 = 1 := by
  omega

/-- Concrete 64-bit witness proving Theorem 4: `matchH2` CAN produce a false positive
    when lane 0 is `0x00` (matching `h2 = 0x00`) and lane 1 is `0x01` (NOT matching `0x00`),
    because lane 0 borrows 1 from lane 1 (`0x01 - 0x01 - 1 = 0xFF`, MSB=1, while `~~~0x01 = 0xFE`,
    MSB=1!). Therefore key equality MUST always be verified after `matchH2`. -/
theorem matchH2_false_positive_witness :
    let ctrl : UInt64 := 0x8080_8080_8080_0100
    let h2 : UInt8 := 0x00
    let res := matchH2 ctrl h2
    -- Lane 1 holds 0x01 != 0x00, yet lane 1's MSB bit (bit 15 = 0x8000) IS set!
    laneByte ctrl 1 = 1 ∧
    (res &&& 0x8000) = 0x8000 := by
  decide

/-- Exact per-lane zero-false-negative lemma: whenever `b = h2`, `v = b ^^^ h2 = 0`,
    and with ANY incoming borrow `bor ∈ {false, true}` from lower lanes,
    `((v - 1 - bor) &&& ~~~v) &&& 0x80 ≠ 0`. -/
theorem matchH2_zero_fn_on_match (b : UInt8) (bor : Bool) :
    let v := b ^^^ b
    let sub := v - 1 - (if bor then 1 else 0)
    (((sub &&& (~~~v)) &&& 0x80) != 0) = true := by
  have hv : b ^^^ b = 0 := by revert b; decide
  dsimp only
  rw [hv]
  cases bor <;> decide

/-- Exact empty/deleted exclusion lemma: for any `h2 < 0x80`, `ctrlEmpty ^^^ h2`
    and `ctrlDeleted ^^^ h2` both have MSB = 1, so `(~~~v) &&& 0x80 = 0`,
    guaranteeing EMPTY and DELETED slots NEVER match ANY `h2 < 0x80` regardless of borrow. -/
theorem matchH2_never_empty_deleted :
    ∀ (h2 : UInt8),
      h2.toNat < 0x80 →
      ((~~~(ctrlEmpty ^^^ h2)) &&& 0x80 = 0) ∧
      ((~~~(ctrlDeleted ^^^ h2)) &&& 0x80 = 0) := by
  decide

theorem matchH2_zero_fn_and_never_empty_deleted (b h2 : UInt8) (bor : Bool)
    (hh2 : h2.toNat < 0x80) :
    let v := b ^^^ h2
    let sub := v - 1 - (if bor then 1 else 0)
    let hit := ((sub &&& (~~~v)) &&& 0x80) != 0
    (b = h2 → hit = true) ∧
    ((b = ctrlEmpty ∨ b = ctrlDeleted) → hit = false) := by
  dsimp only
  constructor
  · intro heq
    subst heq
    exact matchH2_zero_fn_on_match b bor
  · intro hed
    have hzero : (~~~(b ^^^ h2)) &&& 0x80 = 0 := by
      rcases hed with rfl | rfl
      · exact (matchH2_never_empty_deleted h2 hh2).1
      · exact (matchH2_never_empty_deleted h2 hh2).2
    have hand : (((b ^^^ h2) - 1 - (if bor = true then 1 else 0)) &&& ~~~(b ^^^ h2)) &&& 0x80 = 0 := by
      rw [UInt8.and_assoc, hzero, UInt8.and_zero]
    have hbeq : ((((b ^^^ h2) - 1 - (if bor = true then 1 else 0)) &&& ~~~(b ^^^ h2)) &&& 0x80 != 0) = false := by
      rw [hand]; rfl
    exact hbeq

/-! ### Part B: Triangular Group Probing Bijection over Power-of-2 Tables -/

def tri (i : Nat) : Nat := i * (i + 1) / 2

def probe (k h i : Nat) : Nat := (h + tri i) % (2 ^ k)

/-- Arithmetic identity: `2 * tri i = i * (i + 1)`. -/
theorem two_mul_tri (i : Nat) : 2 * tri i = i * (i + 1) := by
  unfold tri
  have heven : 2 ∣ i * (i + 1) := by
    rcases Nat.mod_two_eq_zero_or_one i with h0 | h1
    · refine ⟨(i / 2) * (i + 1), ?_⟩
      have hi : i = 2 * (i / 2) := by omega
      calc i * (i + 1) = (2 * (i / 2)) * (i + 1) := by rw [← hi]
        _ = 2 * ((i / 2) * (i + 1)) := Nat.mul_assoc 2 (i / 2) (i + 1)
    · refine ⟨i * ((i + 1) / 2), ?_⟩
      have hi1 : i + 1 = 2 * ((i + 1) / 2) := by omega
      calc i * (i + 1) = i * (2 * ((i + 1) / 2)) := by rw [← hi1]
        _ = (i * 2) * ((i + 1) / 2) := (Nat.mul_assoc i 2 ((i + 1) / 2)).symm
        _ = (2 * i) * ((i + 1) / 2) := by rw [Nat.mul_comm i 2]
        _ = 2 * (i * ((i + 1) / 2)) := Nat.mul_assoc 2 i ((i + 1) / 2)
  exact Nat.mul_div_cancel' heven

/-- Key parity lemma: for `j ≤ i`, `2 * (tri i - tri j) = (i - j) * (i + j + 1)`. -/
theorem two_mul_tri_diff (i j : Nat) (hji : j ≤ i) :
    2 * (tri i - tri j) = (i - j) * (i + j + 1) := by
  have h1 : 2 * (tri i - tri j) = 2 * tri i - 2 * tri j := Nat.mul_sub_left_distrib 2 (tri i) (tri j)
  rw [h1, two_mul_tri, two_mul_tri]
  have hexpand : i * (i + 1) = (i - j) * (i + j + 1) + j * (j + 1) := by
    let d := i - j
    have hi : i = d + j := (Nat.sub_add_cancel hji).symm
    have hsum : d + j + j + 1 = (d + j + 1) + j := by omega
    calc i * (i + 1)
        = (d + j) * (d + j + 1) := by rw [hi]
      _ = d * (d + j + 1) + j * (d + j + 1) := Nat.add_mul d j (d + j + 1)
      _ = d * (d + j + 1) + (j * d + j * (j + 1)) := by
            congr 1; rw [Nat.add_assoc, Nat.mul_add]
      _ = d * (d + j + 1) + d * j + j * (j + 1) := by
            rw [Nat.mul_comm j d, ← Nat.add_assoc]
      _ = d * ((d + j + 1) + j) + j * (j + 1) := by rw [← Nat.mul_add]
      _ = d * (d + j + j + 1) + j * (j + 1) := by rw [← hsum]
      _ = d * (i + j + 1) + j * (j + 1) := by rw [← hi]
  exact Nat.sub_eq_of_eq_add hexpand

/-- If `2^n ∣ a * b` and `b` is odd, then `2^n ∣ a`. -/
theorem pow2_dvd_of_mul_odd : ∀ (n a b : Nat), b % 2 = 1 → 2 ^ n ∣ a * b → 2 ^ n ∣ a
  | 0, _, _, _, _ => Nat.one_dvd _
  | n + 1, a, b, hodd, hdvd => by
      have h2ab : 2 ∣ a * b := Nat.dvd_trans (by
        refine ⟨2 ^ n, ?_⟩
        rw [Nat.pow_succ, Nat.mul_comm]) hdvd
      have haeven : 2 ∣ a := by
        have hmod : (a * b) % 2 = 0 := Nat.mod_eq_zero_of_dvd h2ab
        rw [Nat.mul_mod, hodd, Nat.mul_one, Nat.mod_mod] at hmod
        exact Nat.dvd_of_mod_eq_zero hmod
      rcases haeven with ⟨a', rfl⟩
      have hdvd' : 2 ^ n ∣ a' * b := by
        rcases hdvd with ⟨q, hq⟩
        refine ⟨q, ?_⟩
        have hpow : 2 ^ (n + 1) = 2 * 2 ^ n := by rw [Nat.pow_succ, Nat.mul_comm]
        rw [hpow, Nat.mul_assoc] at hq
        rw [Nat.mul_assoc] at hq
        exact Nat.eq_of_mul_eq_mul_left (by omega : 0 < 2) hq
      have ih := pow2_dvd_of_mul_odd n a' b hodd hdvd'
      rcases ih with ⟨r, hr⟩
      refine ⟨r, ?_⟩
      rw [hr, Nat.pow_succ, Nat.mul_comm (2 ^ n) 2, Nat.mul_assoc]

/-- Theorem 5: Triangular probing `probe k h i = (h + i*(i+1)/2) % 2^k` is injective
    on `[0, 2^k)`, visiting every single group in a power-of-2 SwissMap table exactly once. -/
theorem triangular_probe_injective (k h i j : Nat)
    (hi : i < 2 ^ k) (hj : j < 2 ^ k)
    (heq : probe k h i = probe k h j) :
    i = j := by
  -- WLOG reduce to proving `j < i → False`
  suffices hlt : ∀ a b : Nat, a < 2 ^ k → b < 2 ^ k → b < a → probe k h a = probe k h b → False by
    rcases Nat.lt_trichotomy i j with h1 | h2 | h3
    · exact False.elim (hlt j i hj hi h1 heq.symm)
    · exact h2
    · exact False.elim (hlt i j hi hj h3 heq)
  intro a b ha hb hba hpeq
  unfold probe at hpeq
  have htriLe : tri b ≤ tri a := by
    have h2 : 2 * tri b ≤ 2 * tri a := by
      rw [two_mul_tri, two_mul_tri]
      exact Nat.mul_le_mul (Nat.le_of_lt hba) (Nat.add_le_add_right (Nat.le_of_lt hba) 1)
    omega
  -- `(h + tri a) % 2^k = (h + tri b) % 2^k` implies `2^k ∣ (tri a - tri b)`
  have hdvdDiff : 2 ^ k ∣ (tri a - tri b) := by
    have hsub : (h + tri a) - (h + tri b) = tri a - tri b := by omega
    rw [← hsub]
    have hle : h + tri b ≤ h + tri a := by omega
    have hmod0 : ((h + tri a) - (h + tri b)) % 2 ^ k = 0 := by
      have := Nat.sub_mod_eq_zero_of_mod_eq hpeq
      exact this
    exact Nat.dvd_of_mod_eq_zero hmod0
  -- Multiply by 2: `2^(k+1) ∣ 2 * (tri a - tri b) = (a - b) * (a + b + 1)`
  have hdvdProd : 2 ^ (k + 1) ∣ (a - b) * (a + b + 1) := by
    rw [← two_mul_tri_diff a b (Nat.le_of_lt hba)]
    rcases hdvdDiff with ⟨q, hq⟩
    refine ⟨q, ?_⟩
    rw [hq, Nat.pow_succ, Nat.mul_comm (2 ^ k) 2, Nat.mul_assoc]
  -- Case split on parity of `(a - b)`:
  rcases Nat.mod_two_eq_zero_or_one (a - b) with heven | hodd
  · -- `(a - b)` is even => `(a + b + 1)` is odd => `2^(k+1) ∣ (a - b)`
    have hsumOdd : (a + b + 1) % 2 = 1 := by omega
    have hdvdAB : 2 ^ (k + 1) ∣ (a - b) := pow2_dvd_of_mul_odd (k + 1) (a - b) (a + b + 1) hsumOdd hdvdProd
    have hpos : 0 < a - b := by omega
    have hge : 2 ^ (k + 1) ≤ a - b := Nat.le_of_dvd hpos hdvdAB
    have hpow : 2 ^ (k + 1) = 2 * 2 ^ k := by rw [Nat.pow_succ, Nat.mul_comm]
    omega
  · -- `(a - b)` is odd => `2^(k+1) ∣ (a + b + 1)`
    have hcomm : (a - b) * (a + b + 1) = (a + b + 1) * (a - b) := Nat.mul_comm _ _
    rw [hcomm] at hdvdProd
    have hdvdSum : 2 ^ (k + 1) ∣ (a + b + 1) := pow2_dvd_of_mul_odd (k + 1) (a + b + 1) (a - b) hodd hdvdProd
    have hpos : 0 < a + b + 1 := by omega
    have hge : 2 ^ (k + 1) ≤ a + b + 1 := Nat.le_of_dvd hpos hdvdSum
    have hpow : 2 ^ (k + 1) = 2 * 2 ^ k := by rw [Nat.pow_succ, Nat.mul_comm]
    omega

/-- Theorem 6 (negative counterexample): When group count `m = 6` is NOT a power of 2,
    triangular probing collides (`probe 0 0 = probe 0 3 mod 6`) and fails to cover all groups. -/
theorem non_pow2_probe_collision_counterexample :
    (0 + tri 0) % 6 = (0 + tri 3) % 6 ∧ (0 : Nat) ≠ 3 := by
  decide

/-- Helper: bitwise characterization of `laneMSB w j` via `Nat.testBit`. -/
theorem laneMSB_eq_testBit (w : UInt64) (j : Nat) :
    laneMSB w j = if Nat.testBit w.toNat (8 * j + 7) then 1 else 0 := by
  unfold laneMSB
  rw [Nat.testBit_eq_decide_div_mod_eq]
  cases h : (w.toNat / 2 ^ (8 * j + 7)) % 2 with
  | zero => simp
  | succ n =>
      have hlt : (w.toNat / 2 ^ (8 * j + 7)) % 2 < 2 := Nat.mod_lt _ (by decide)
      have hn : n = 0 := by omega
      subst hn
      simp

theorem laneByte_broadcastByte (h2 : UInt8) (j : Nat) (hj : j < 8) :
    laneByte (broadcastByte h2) j = h2.toNat := by
  revert h2
  match j, hj with
  | 0, _ => decide
  | 1, _ => decide
  | 2, _ => decide
  | 3, _ => decide
  | 4, _ => decide
  | 5, _ => decide
  | 6, _ => decide
  | 7, _ => decide

theorem testBit_laneByte (x j b : Nat) (hb : b < 8) :
    Nat.testBit ((x / 2 ^ (8 * j)) % 256) b = Nat.testBit x (8 * j + b) := by
  rw [show (256 : Nat) = 2 ^ 8 by decide, Nat.testBit_mod_two_pow,
      decide_eq_true hb, Bool.true_and, Nat.testBit_div_two_pow, Nat.add_comm]

theorem testBit_lane_zero_iff (x j : Nat) :
    (x / 2 ^ (8 * j)) % 256 = 0 ↔ ∀ b < 8, Nat.testBit x (8 * j + b) = false := by
  constructor
  · intro h0 b hb
    rw [← testBit_laneByte x j b hb, h0, Nat.zero_testBit]
  · intro hbits
    apply Nat.eq_of_testBit_eq
    intro b
    rw [Nat.zero_testBit]
    by_cases hb : b < 8
    · rw [testBit_laneByte x j b hb, hbits b hb]
    · rw [show (256 : Nat) = 2 ^ 8 by decide, Nat.testBit_mod_two_pow]
      simp [hb]

theorem testBit_eq_of_laneByte_eq (x y j b : Nat) (hb : b < 8)
    (heq : (x / 2 ^ (8 * j)) % 256 = (y / 2 ^ (8 * j)) % 256) :
    Nat.testBit x (8 * j + b) = Nat.testBit y (8 * j + b) := by
  rw [← testBit_laneByte x j b hb, ← testBit_laneByte y j b hb, heq]

theorem bitsetMSB_testBit_true (j : Nat) (hj : j < 8) :
    Nat.testBit bitsetMSB.toNat (8 * j + 7) = true := by
  match j, hj with
  | 0, _ => decide
  | 1, _ => decide
  | 2, _ => decide
  | 3, _ => decide
  | 4, _ => decide
  | 5, _ => decide
  | 6, _ => decide
  | 7, _ => decide

theorem sub_bitsetLSB_msb_one (v : UInt64) (j : Nat) (hj : j < 8)
    (hzero : laneByte v j = 0) :
    Nat.testBit (v - bitsetLSB).toNat (8 * j + 7) = true := by
  rw [Nat.testBit_eq_decide_div_mod_eq, UInt64.toNat_sub]
  have hvlt : v.toNat < 2 ^ 64 := v.toBitVec.isLt
  unfold laneByte at hzero
  simp only [bitsetLSB, UInt64.toNat_ofNat] at *
  match j, hj with
  | 0, _ => simp only [decide_eq_true_eq]; omega
  | 1, _ => simp only [decide_eq_true_eq]; omega
  | 2, _ => simp only [decide_eq_true_eq]; omega
  | 3, _ => simp only [decide_eq_true_eq]; omega
  | 4, _ => simp only [decide_eq_true_eq]; omega
  | 5, _ => simp only [decide_eq_true_eq]; omega
  | 6, _ => simp only [decide_eq_true_eq]; omega
  | 7, _ => simp only [decide_eq_true_eq]; omega

theorem testBit_complement_uint64 (v : UInt64) (k : Nat) (hk : k < 64) :
    Nat.testBit (~~~v).toNat k = !Nat.testBit v.toNat k := by
  change (~~~v).toBitVec.getLsbD k = !v.toBitVec.getLsbD k
  rw [UInt64.toBitVec_not, BitVec.getLsbD_not, decide_eq_true hk, Bool.true_and]

/-- Direct 64-bit SWAR Theorem 3a: For ANY 64-bit control word `ctrl : UInt64`,
    ANY valid `h2 : UInt8` (`h2 < 0x80`), and ANY lane `j < 8`, if lane `j` holds
    `h2`, then `laneMSB (matchH2 ctrl h2) j = 1` (zero false negatives on full 64-bit word!). -/
theorem matchH2_64_no_false_negatives (ctrl : UInt64) (h2 : UInt8) (j : Nat)
    (hj : j < 8) (hmatch : laneByte ctrl j = h2.toNat) :
    laneMSB (matchH2 ctrl h2) j = 1 := by
  rw [laneMSB_eq_testBit]
  let v := ctrl ^^^ broadcastByte h2
  have hvzero : laneByte v j = 0 := by
    unfold laneByte
    rw [testBit_lane_zero_iff]
    intro b hb
    rw [UInt64.toNat_xor, Nat.testBit_xor]
    have hbc : laneByte (broadcastByte h2) j = h2.toNat := laneByte_broadcastByte h2 j hj
    have hbitEq : Nat.testBit ctrl.toNat (8 * j + b) = Nat.testBit (broadcastByte h2).toNat (8 * j + b) :=
      testBit_eq_of_laneByte_eq ctrl.toNat (broadcastByte h2).toNat j b hb (by unfold laneByte at hmatch hbc; omega)
    rw [hbitEq, Bool.xor_self]
  have hsubBit : Nat.testBit (v - bitsetLSB).toNat (8 * j + 7) = true :=
    sub_bitsetLSB_msb_one v j hj hvzero
  have hvBit : Nat.testBit v.toNat (8 * j + 7) = false :=
    (testBit_lane_zero_iff v.toNat j).mp hvzero 7 (by decide)
  have hnotvBit : Nat.testBit (~~~v).toNat (8 * j + 7) = true := by
    rw [testBit_complement_uint64 v (8 * j + 7) (by omega), hvBit]
    rfl
  have hmsbBit : Nat.testBit bitsetMSB.toNat (8 * j + 7) = true := bitsetMSB_testBit_true j hj
  have hres : Nat.testBit (matchH2 ctrl h2).toNat (8 * j + 7) = true := by
    unfold matchH2
    change Nat.testBit (((v - bitsetLSB) &&& ~~~v) &&& bitsetMSB).toNat (8 * j + 7) = true
    rw [UInt64.toNat_and, Nat.testBit_and, UInt64.toNat_and, Nat.testBit_and, hsubBit, hnotvBit, hmsbBit]
    rfl
  rw [hres]
  rfl

/-- Direct 64-bit SWAR Theorem 3b: For ANY 64-bit control word `ctrl : UInt64`,
    ANY valid `h2 : UInt8` (`h2 < 0x80`), and ANY lane `j < 8`, if lane `j` holds
    `ctrlEmpty (0x80)` or `ctrlDeleted (0xFE)`, then `laneMSB (matchH2 ctrl h2) j = 0`! -/
theorem matchH2_64_never_empty_deleted (ctrl : UInt64) (h2 : UInt8) (j : Nat)
    (hj : j < 8) (hh2 : h2.toNat < 0x80)
    (hed : laneByte ctrl j = ctrlEmpty.toNat ∨ laneByte ctrl j = ctrlDeleted.toNat) :
    laneMSB (matchH2 ctrl h2) j = 0 := by
  rw [laneMSB_eq_testBit]
  let v := ctrl ^^^ broadcastByte h2
  have hctrlMSB : Nat.testBit ctrl.toNat (8 * j + 7) = true := by
    rw [← testBit_laneByte ctrl.toNat j 7 (by decide)]
    unfold laneByte at hed
    rcases hed with he | hd
    · rw [he]; decide
    · rw [hd]; decide
  have hbcMSB : Nat.testBit (broadcastByte h2).toNat (8 * j + 7) = false := by
    rw [← testBit_laneByte (broadcastByte h2).toNat j 7 (by decide)]
    have hbc := laneByte_broadcastByte h2 j hj
    unfold laneByte at hbc
    rw [hbc, Nat.testBit_eq_decide_div_mod_eq]
    have : h2.toNat / 2 ^ 7 % 2 = 0 := by omega
    simp [this]
  have hvMSB : Nat.testBit v.toNat (8 * j + 7) = true := by
    rw [UInt64.toNat_xor, Nat.testBit_xor, hctrlMSB, hbcMSB]
    rfl
  have hnotvMSB : Nat.testBit (~~~v).toNat (8 * j + 7) = false := by
    rw [testBit_complement_uint64 v (8 * j + 7) (by omega), hvMSB]
    rfl
  have hres : Nat.testBit (matchH2 ctrl h2).toNat (8 * j + 7) = false := by
    unfold matchH2
    change Nat.testBit (((v - bitsetLSB) &&& ~~~v) &&& bitsetMSB).toNat (8 * j + 7) = false
    rw [UInt64.toNat_and, Nat.testBit_and, UInt64.toNat_and, Nat.testBit_and, hnotvMSB]
    simp
  rw [hres]
  rfl

#print axioms matchFull_lane_exact
#print axioms matchEmpty_lane_exact
#print axioms zero_lane_sub_has_msb
#print axioms matchH2_false_positive_witness
#print axioms matchH2_zero_fn_and_never_empty_deleted
#print axioms matchH2_64_no_false_negatives
#print axioms matchH2_64_never_empty_deleted
#print axioms triangular_probe_injective
#print axioms non_pow2_probe_collision_counterexample

end LLGoNewGen.SwissMap
