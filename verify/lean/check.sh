#!/usr/bin/env bash
# check.sh: Machine-checked verification gate for LLGo NewGen Lean 4 proofs.
#
# Enforces:
#   1. Exact pinned Lean version from verify/lean/lean-toolchain (no drift).
#   2. Every verify/lean/*.lean file compiles with `-DwarningAsError=true`
#      (zero warnings, zero errors, exit code 0).
#   3. Every required main theorem listed in the explicit audit manifest MUST
#      emit `#print axioms` and use ONLY standard Lean kernel axioms
#      ({propext, Classical.choice, Quot.sound}) — deleting any `#print axioms`
#      line or introducing `sorryAx`, `Lean.ofReduceBool`, or `Lean.trustCompiler`
#      immediately fails CI.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

LEAN_BIN="${LEAN:-lean}"
EXPECTED_TOOLCHAIN="$(tr -d '[:space:]' < lean-toolchain)"
EXPECTED_VER="${EXPECTED_TOOLCHAIN#*:v}"

if ! command -v "$LEAN_BIN" >/dev/null 2>&1; then
  echo "FAIL: lean binary '$LEAN_BIN' not found in PATH" >&2
  exit 1
fi

ACTUAL_VER_LINE="$("$LEAN_BIN" --version | head -n 1)"
if [[ "$ACTUAL_VER_LINE" != *"version ${EXPECTED_VER}"* ]]; then
  echo "FAIL: Lean version mismatch: expected ${EXPECTED_VER} (from lean-toolchain), got: ${ACTUAL_VER_LINE}" >&2
  exit 1
fi
echo "Lean toolchain verified: ${ACTUAL_VER_LINE}"

shopt -s nullglob
REQUIRED_FILES=(
  "CFenceEpoch.lean"
  "CGUSharding.lean"
  "CacheSoundness.lean"
  "CoroRootChain.lean"
  "Defer.lean"
  "Escape.lean"
  "KeepSucc.lean"
  "SliceGrow.lean"
  "SlotAlloc.lean"
  "SwissMap.lean"
)

FILES=("$@")
if [[ ${#FILES[@]} -eq 0 ]]; then
  for rf in "${REQUIRED_FILES[@]}"; do
    if [[ ! -f "$rf" ]]; then
      echo "FAIL: required Lean proof file '$rf' is missing from $SCRIPT_DIR" >&2
      exit 1
    fi
  done
  FILES=(*.lean)
fi
if [[ ${#FILES[@]} -eq 0 ]]; then
  echo "FAIL: no .lean files found in $SCRIPT_DIR" >&2
  exit 1
fi

FAILED=0
for f in "${FILES[@]}"; do
  echo "=== Checking $f ==="
  OUT=""
  if ! OUT="$("$LEAN_BIN" -DwarningAsError=true "$f" 2>&1)"; then
    echo "FAIL: $f failed to typecheck (with -DwarningAsError=true):" >&2
    printf '%s\n' "$OUT" >&2
    FAILED=1
    continue
  fi

  if ! python3 - "$f" "$OUT" <<'PY'
import re, sys

fname, out = sys.argv[1], sys.argv[2]
allowed = {"propext", "Classical.choice", "Quot.sound"}

# Explicit audit manifest: deleting any required theorem or its `#print axioms`
# immediately fails CI instead of silently passing on another theorem.
required = {
    "CacheSoundness.lean": [
        "LLGoNewGen.CacheSoundness.cache_reuse_sound",
        "LLGoNewGen.CacheSoundness.shared_dep_reuse_across_binaries",
        "LLGoNewGen.CacheSoundness.plan_hit_local_edit_forces_relink",
        "LLGoNewGen.CacheSoundness.omitted_fact_counterexample",
    ],
    "CFenceEpoch.lean": [
        "LLGoNewGen.CFenceEpoch.fenced_never_zero",
        "LLGoNewGen.CFenceEpoch.safe_and_fenced_disjoint",
        "LLGoNewGen.CFenceEpoch.advanceEpoch_valid_and_monotone",
        "LLGoNewGen.CFenceEpoch.stale_site_never_fastpath",
        "LLGoNewGen.CFenceEpoch.saturated_always_fenced",
        "LLGoNewGen.CFenceEpoch.naive_wrap_counterexample",
    ],
    "CGUSharding.lean": [
        "LLGoNewGen.CGUSharding.shard_partition_exact",
        "LLGoNewGen.CGUSharding.cross_shard_ref_linkable",
        "LLGoNewGen.CGUSharding.coro_pair_colocated_preserves_internal",
        "LLGoNewGen.CGUSharding.single_func_edit_isolated",
        "LLGoNewGen.CGUSharding.unpromoted_internal_cross_ref_invalid",
        "LLGoNewGen.CGUSharding.split_coro_pair_forces_promotion",
    ],
    "CoroRootChain.lean": [
        "LLGoNewGen.CoroRootChain.unmanaged_ptrs_irrelevant_to_gc_mark",
        "LLGoNewGen.CoroRootChain.retOut_no_postwrite_safepoint_sound",
        "LLGoNewGen.CoroRootChain.counterexample_gc_object_omitted_unsafe",
        "LLGoNewGen.CoroRootChain.counterexample_postwrite_safepoint_unsafe",
    ],
    "Defer.lean": [
        "LLGoNewGen.Defer.path_strictly_increasing",
        "LLGoNewGen.Defer.pendingDesc_strictly_decreasing",
        "LLGoNewGen.Defer.runner_executes_exact_lifo_once",
        "LLGoNewGen.Defer.gcframe_exit_balanced_and_internal_rooted",
        "LLGoNewGen.Defer.premature_pop_counterexample",
        "LLGoNewGen.Defer.missing_unwind_pop_counterexample",
    ],
    "Escape.lean": [
        "LLGoNewGen.Escape.no_escape_sound",
        "LLGoNewGen.Escape.slot_reuse_cycle_sound",
        "LLGoNewGen.Escape.slot_reuse_stale_counterexample",
        "LLGoNewGen.Escape.cross_suspend_stack_sound",
        "LLGoNewGen.Escape.cross_suspend_dangling_counterexample",
    ],
    "KeepSucc.lean": [
        "LLGoNewGen.KeepSucc.filterNotDrop_length_eq",
        "LLGoNewGen.KeepSucc.filterNotDrop_preserves_kept",
        "LLGoNewGen.KeepSucc.keepSucc_phi_exact",
        "LLGoNewGen.KeepSucc.keepSucc_wrong_index_counterexample",
    ],
    "SliceGrow.lean": [
        "LLGoNewGen.SliceGrow.sizeClasses_len_32",
        "LLGoNewGen.SliceGrow.sizeClasses_simd16_aligned",
        "LLGoNewGen.SliceGrow.sizeClasses_strictly_increasing",
        "LLGoNewGen.SliceGrow.roundUpSize_ge",
        "LLGoNewGen.SliceGrow.nextSliceCap_ge",
        "LLGoNewGen.SliceGrow.checkedAllocBytes_sound",
        "LLGoNewGen.SliceGrow.growSlice_copy_and_clear_in_bounds",
        "LLGoNewGen.SliceGrow.unchecked_wasm32_wrap_counterexample",
        "LLGoNewGen.SliceGrow.roundUpSize_page_overflow_counterexample",
    ],
    "SlotAlloc.lean": [
        "LLGoNewGen.SlotAlloc.coloring_yields_valid_plan",
        "LLGoNewGen.SlotAlloc.compatible_coloring_yields_valid_plan",
        "LLGoNewGen.SlotAlloc.linear_fallback_yields_valid_plan",
        "LLGoNewGen.SlotAlloc.disjoint_roots_reuse_slot_valid",
        "LLGoNewGen.SlotAlloc.missing_root_invalid",
        "LLGoNewGen.SlotAlloc.collision_invalid",
        "LLGoNewGen.SlotAlloc.bitmap_mismatch_invalid",
    ],
    "SwissMap.lean": [
        "LLGoNewGen.SwissMap.matchFull_lane_exact",
        "LLGoNewGen.SwissMap.matchEmpty_lane_exact",
        "LLGoNewGen.SwissMap.zero_lane_sub_has_msb",
        "LLGoNewGen.SwissMap.matchH2_false_positive_witness",
        "LLGoNewGen.SwissMap.matchH2_zero_fn_and_never_empty_deleted",
        "LLGoNewGen.SwissMap.matchH2_64_no_false_negatives",
        "LLGoNewGen.SwissMap.matchH2_64_never_empty_deleted",
        "LLGoNewGen.SwissMap.triangular_probe_injective",
        "LLGoNewGen.SwissMap.non_pow2_probe_collision_counterexample",
    ],
}

if re.search(r'(warning:|error:|sorryAx|Lean\.ofReduceBool|Lean\.trustCompiler)', out):
    print(f"FAIL: {fname} contains warning/error/forbidden axiom:\n{out}", file=sys.stderr)
    sys.exit(1)

no_ax = re.findall(r"'([^']+)' does not depend on any axioms", out)
with_ax = re.findall(r"'([^']+)' depends on axioms:\s*\[([^\]]+)\]", out, flags=re.S)

audited = set(no_ax)
for thm, ax_str in with_ax:
    audited.add(thm)
    axioms = [a.strip() for a in ax_str.split(",") if a.strip()]
    bad = [a for a in axioms if a not in allowed]
    if bad:
        print(f"FAIL: {fname}: theorem {thm} uses disallowed axioms: {bad}", file=sys.stderr)
        sys.exit(1)

want = required.get(fname)
if want is None:
    print(f"FAIL: {fname} is not registered in check.sh required theorem manifest", file=sys.stderr)
    sys.exit(1)

missing = [t for t in want if t not in audited]
if missing:
    print(f"FAIL: {fname} missing required '#print axioms' theorems: {missing}", file=sys.stderr)
    sys.exit(1)

print(f"PASS: {fname} ({len(want)}/{len(want)} required theorems axiom-checked; -DwarningAsError=true)")
PY
  then
    FAILED=1
  fi
done

if [[ "$FAILED" -ne 0 ]]; then
  exit 1
fi
echo "ALL LEAN 4 PROOFS PASSED (${#FILES[@]} files, all manifest theorems verified)."
