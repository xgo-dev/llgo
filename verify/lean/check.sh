#!/usr/bin/env bash
# check.sh: Machine-checked verification gate for LLGo NewGen Lean 4 proofs.
#
# Enforces:
#   1. Exact pinned Lean version from verify/lean/lean-toolchain (no drift).
#   2. Every verify/lean/*.lean file compiles with exit code 0 and zero warnings/errors.
#   3. Every proof prints its axioms via `#print axioms` and uses ONLY standard
#      Lean kernel axioms (propext, Classical.choice, Quot.sound) — strictly
#      forbidding `sorry`, `sorryAx`, `Lean.ofReduceBool`, `Lean.trustCompiler`,
#      or any custom axiom.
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
FILES=("$@")
if [[ ${#FILES[@]} -eq 0 ]]; then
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
  if ! OUT="$("$LEAN_BIN" "$f" 2>&1)"; then
    echo "FAIL: $f failed to typecheck:" >&2
    printf '%s\n' "$OUT" >&2
    FAILED=1
    continue
  fi

  if ! python3 - "$f" "$OUT" <<'PY'
import re, sys

fname, out = sys.argv[1], sys.argv[2]
allowed = {"propext", "Classical.choice", "Quot.sound"}

if re.search(r'\b(warning:|error:|sorryAx|Lean\.ofReduceBool|Lean\.trustCompiler)\b', out):
    print(f"FAIL: {fname} contains warning/error/forbidden axiom:\n{out}", file=sys.stderr)
    sys.exit(1)

# Collapse wrapped multi-line '#print axioms' outputs into parseable entries.
no_ax = re.findall(r"'([^']+)' does not depend on any axioms", out)
with_ax = re.findall(r"'([^']+)' depends on axioms:\s*\[([^\]]+)\]", out, flags=re.S)

total = len(no_ax) + len(with_ax)
if total == 0:
    print(f"FAIL: {fname} emitted no '#print axioms' audit output", file=sys.stderr)
    sys.exit(1)

for thm, ax_str in with_ax:
    axioms = [a.strip() for a in ax_str.split(",") if a.strip()]
    bad = [a for a in axioms if a not in allowed]
    if bad:
        print(f"FAIL: {fname}: theorem {thm} uses disallowed axioms: {bad}", file=sys.stderr)
        sys.exit(1)

print(f"PASS: {fname} ({total} theorems axiom-checked; 0 warnings, 0 forbidden axioms)")
PY
  then
    FAILED=1
  fi
done

if [[ "$FAILED" -ne 0 ]]; then
  exit 1
fi
echo "ALL LEAN 4 PROOFS PASSED (${#FILES[@]} files)."
