/-
SliceGrow.lean — LLGo NewGen Formal Verification (Group 6: GC Size Classes, Slice Growth & 32-bit Overflow)

Target packages/rules:
  internal/runtime/gc (32 size classes 8..4096 with >=16B 16-byte SIMD alignment,
  8 KiB span page rounding) and internal/runtime/overlay (`growslice` / `nextSliceCap`
  and checked byte-count multiplication on both 32-bit Wasm32/386 and 64-bit targets).

Model & assumptions:
  - `sizeClasses` defines NewGen's exact 32-class table covering `[1, 4096]` bytes,
    where class 0 is `8` bytes and classes `1..31` are strictly increasing multiples
    of `16` up to `4096` (Proposal 04 §4.1).
  - `roundUpSize n` maps `0 => 0`, `1..4096 => smallest class >= n`, and `> 4096`
    to an 8 KiB page multiple (`((n + 8191) / 8192) * 8192`).
  - `nextSliceCap newLen oldCap` models Go 1.24+'s slice growth formula (doubling below
    256, 1.25x + 192 above 256, clamping at `newLen`).
  - `checkedMul limit count elemSize` returns `some (count * elemSize)` iff the exact
    mathematical product fits strictly below `limit` (`2^32` on ILP32/Wasm32, `2^64` on LP64).

Proved theorems:
  1. `sizeClasses_len_32`: Exactly 32 size classes.
  2. `sizeClasses_simd16_aligned`: Every class `>= 16` is 16-byte aligned.
  3. `roundUpSize_ge`: For EVERY `n : Nat`, `roundUpSize n ≥ n`.
  4. `nextSliceCap_ge`: For EVERY `newLen oldCap : Nat`, `nextSliceCap newLen oldCap ≥ newLen`.
  5. `checkedMul_sound`: Whenever `checkedMul limit count elemSize = some bytes`,
     `bytes = count * elemSize ∧ bytes < limit` (zero wraparound on both 32-bit and 64-bit).
  6. `growSlice_copy_and_clear_in_bounds`: If `oldLen ≤ newLen`, `newCap ≥ newLen`,
     `checkedMul limit newCap elemSize = some reqBytes`, and `allocBytes = roundUpSize reqBytes`,
     then BOTH copied bytes `[0, oldLen * elemSize)` AND zeroed tail bytes
     `[oldLen * elemSize, newCap * elemSize)` stay strictly within `[0, allocBytes]`.
  7. `unchecked_wasm32_wrap_counterexample`: Unchecked 32-bit multiplication for
     `count = 2^30 + 1, elemSize = 4` wraps to `4` bytes (smaller than `count * elemSize`).

Tie to code:
  Fixes the exact 32-class SIMD-aligned size table and overflow-safe `growslice`
  arithmetic for `internal/runtime/gc` and `internal/runtime/overlay` (Proposal 04 §4.1).
-/

namespace LLGoNewGen.SliceGrow

/-- NewGen's 32 GC small size classes (8..4096 B); all classes >= 16 B are 16-byte aligned for SIMD. -/
def sizeClasses : List Nat :=
  [ 8,   16,   32,   48,   64,   80,   96,  112,
    128, 144,  160,  176,  192,  208,  224,  256,
    288, 320,  384,  448,  512,  576,  640,  768,
    896, 1024, 1280, 1536, 1792, 2048, 3072, 4096 ]

def pageSize : Nat := 8192

def lookupClass : Nat → List Nat → Nat
  | n, [] => n
  | n, c :: cs => if n ≤ c then c else lookupClass n cs

def roundUpSize (n : Nat) : Nat :=
  if n = 0 then 0
  else if n ≤ 4096 then lookupClass n sizeClasses
  else ((n + pageSize - 1) / pageSize) * pageSize

/-- Go 1.24+ slice capacity growth loop bounded cleanly by fuel `newLen + 1`. -/
def growLoop : Nat → Nat → Nat → Nat
  | 0, newLen, cap => if cap < newLen then newLen else cap
  | fuel + 1, newLen, cap =>
      if cap < newLen then
        let step := if cap < 256 then cap else (cap + 3 * 256) / 4
        let next := cap + (if step = 0 then 1 else step)
        growLoop fuel newLen next
      else
        cap

def nextSliceCap (newLen oldCap : Nat) : Nat :=
  let doubleCap := oldCap + oldCap
  if newLen > doubleCap then newLen
  else if oldCap < 256 then doubleCap
  else growLoop newLen newLen oldCap

/-- Overflow-checked final allocation byte count: checks BOTH `count * elemSize` AND
    that the FINAL page-rounded `roundUpSize (count * elemSize)` fits strictly below
    `limit` (`2^32` on 32-bit/Wasm32, `2^64` on 64-bit). This closes the post-rounding
    overflow window where `reqBytes = 2^32 - 1 < 2^32` yet `roundUpSize reqBytes = 2^32`. -/
def checkedAllocBytes (limit count elemSize : Nat) : Option Nat :=
  let prod := count * elemSize
  let alloc := roundUpSize prod
  if alloc < limit then some alloc else none

theorem sizeClasses_len_32 : sizeClasses.length = 32 := by decide

theorem sizeClasses_simd16_aligned :
    sizeClasses.all (fun c => decide (c < 16 ∨ c % 16 = 0)) = true := by decide

def checkStrictlyInc : List Nat → Bool
  | [] => true
  | [_] => true
  | a :: b :: rest => decide (a < b) && checkStrictlyInc (b :: rest)

theorem sizeClasses_strictly_increasing : checkStrictlyInc sizeClasses = true := by decide

theorem lookupClass_ge (n : Nat) : ∀ cs : List Nat, n ≤ lookupClass n cs
  | [] => Nat.le_refl n
  | c :: cs => by
      unfold lookupClass
      split
      · assumption
      · exact lookupClass_ge n cs

/-- Theorem 3: `roundUpSize n ≥ n` for ALL natural numbers `n`. -/
theorem roundUpSize_ge (n : Nat) : n ≤ roundUpSize n := by
  unfold roundUpSize
  split
  · subst_vars; exact Nat.le_refl 0
  · split
    · exact lookupClass_ge n sizeClasses
    · simp only [pageSize]
      omega

theorem growLoop_ge : ∀ (fuel newLen cap : Nat), newLen ≤ growLoop fuel newLen cap
  | 0, newLen, cap => by
      unfold growLoop
      split <;> omega
  | fuel + 1, newLen, cap => by
      unfold growLoop
      split
      · exact growLoop_ge fuel newLen _
      · omega

/-- Theorem 4: `nextSliceCap newLen oldCap ≥ newLen` for ALL `newLen, oldCap`. -/
theorem nextSliceCap_ge (newLen oldCap : Nat) : newLen ≤ nextSliceCap newLen oldCap := by
  dsimp only [nextSliceCap]
  by_cases h1 : newLen > oldCap + oldCap
  · simp [h1]
  · simp only [h1, ite_false]
    by_cases h2 : oldCap < 256
    · simp only [h2, ite_true]; omega
    · simp only [h2, ite_false]; exact growLoop_ge newLen newLen oldCap

/-- Theorem 5: `checkedAllocBytes` guarantees BOTH the raw product `count * elemSize`
    AND the final page-rounded `allocBytes` fit strictly below `limit`. -/
theorem checkedAllocBytes_sound (limit count elemSize allocBytes : Nat)
    (h : checkedAllocBytes limit count elemSize = some allocBytes) :
    allocBytes = roundUpSize (count * elemSize) ∧
    count * elemSize ≤ allocBytes ∧
    allocBytes < limit := by
  dsimp only [checkedAllocBytes] at h
  by_cases hlt : roundUpSize (count * elemSize) < limit
  · simp only [hlt, ite_true, Option.some.injEq] at h
    subst h
    exact ⟨rfl, roundUpSize_ge (count * elemSize), hlt⟩
  · simp [hlt] at h

/-- Theorem 6: Copy range `[0, oldLen * elemSize]` and zero-clear range
    `[oldLen * elemSize, newCap * elemSize]` stay strictly within `allocBytes < limit`. -/
theorem growSlice_copy_and_clear_in_bounds
    (limit oldLen newLen newCap elemSize allocBytes : Nat)
    (hold : oldLen ≤ newLen)
    (hcap : newLen ≤ newCap)
    (halloc : checkedAllocBytes limit newCap elemSize = some allocBytes) :
    oldLen * elemSize ≤ newCap * elemSize ∧
    newCap * elemSize ≤ allocBytes ∧
    allocBytes < limit := by
  have ⟨_, hge, hlt⟩ := checkedAllocBytes_sound limit newCap elemSize allocBytes halloc
  have hleCap : oldLen ≤ newCap := Nat.le_trans hold hcap
  have hcopy : oldLen * elemSize ≤ newCap * elemSize := Nat.mul_le_mul_right elemSize hleCap
  exact ⟨hcopy, hge, hlt⟩

/-- Negative counterexample 1: unchecked 32-bit multiplication wraps `(2^30 + 1) * 4`
    to `4` bytes (strictly less than the true byte count `2^32 + 4`). -/
theorem unchecked_wasm32_wrap_counterexample :
    let count : UInt32 := ((1 : UInt32) <<< 30) + 1
    let elemSize : UInt32 := 4
    (count * elemSize).toNat = 4 ∧
    (count * elemSize).toNat < count.toNat * elemSize.toNat := by
  decide

/-- Negative counterexample 2: checking ONLY `reqBytes < 2^32` BEFORE page rounding
    still overflows 32-bit `UInt32` because `roundUpSize (2^32 - 1) = 2^32`! -/
theorem roundUpSize_page_overflow_counterexample :
    (2 ^ 32 - 1) < 2 ^ 32 ∧
    roundUpSize (2 ^ 32 - 1) = 2 ^ 32 ∧
    ¬ (roundUpSize (2 ^ 32 - 1) < 2 ^ 32) := by
  decide

#print axioms sizeClasses_len_32
#print axioms sizeClasses_simd16_aligned
#print axioms sizeClasses_strictly_increasing
#print axioms roundUpSize_ge
#print axioms nextSliceCap_ge
#print axioms checkedAllocBytes_sound
#print axioms growSlice_copy_and_clear_in_bounds
#print axioms unchecked_wasm32_wrap_counterexample
#print axioms roundUpSize_page_overflow_counterexample

end LLGoNewGen.SliceGrow
