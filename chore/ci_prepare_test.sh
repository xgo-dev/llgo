#!/usr/bin/env bash
# Unit tests for chore/ci_prepare_classify.sh, CI shell syntax, and workflow YAML.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CLASSIFY="$REPO_ROOT/chore/ci_prepare_classify.sh"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

new_repo() {
  local dir="$1"
  mkdir -p "$dir"
  git -C "$dir" init -q -b dev
  git -C "$dir" config user.email "ci-test@example.com"
  git -C "$dir" config user.name "CI Test"
  mkdir -p "$dir/doc/_readme" "$dir/pkg/testdata"
  printf '# README\n' > "$dir/README.md"
  printf 'package main\n' > "$dir/main.go"
  printf '# Guide\n' > "$dir/doc/guide.md"
  printf '# Example\n' > "$dir/doc/_readme/example.md"
  printf 'fixture\n' > "$dir/pkg/testdata/sample.md"
  printf 'Apache-2.0\n' > "$dir/LICENSE"
  git -C "$dir" add .
  git -C "$dir" commit -q -m "base"
  git -C "$dir" rev-parse HEAD
}

assert_classify() {
  local name="$1"
  local want="$2"
  shift 2
  local got
  got="$(bash "$CLASSIFY" "$@")"
  if [[ "$got" != "$want" ]]; then
    echo "FAIL [$name]: got=$got want=$want" >&2
    exit 1
  fi
  echo "PASS [$name]: $got"
}

# 1. Push and workflow_dispatch always run code CI.
R1="$TMP_DIR/r1"
BASE="$(new_repo "$R1")"
printf 'updated\n' >> "$R1/README.md"
git -C "$R1" add README.md
git -C "$R1" commit -q -m "docs edit"
HEAD="$(git -C "$R1" rev-parse HEAD)"
assert_classify "push_always_true" "true" --event-name push --base-sha "$BASE" --head-sha "$HEAD" --repo "$R1"
assert_classify "dispatch_always_true" "true" --event-name workflow_dispatch --base-sha "$BASE" --head-sha "$HEAD" --repo "$R1"
assert_classify "pr_docs_only_skip" "false" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R1"

# 2. PR adding markdown, rst, doc/**, LICENSE, THIRD_PARTY_NOTICES.md -> skip.
R2="$TMP_DIR/r2"
BASE="$(new_repo "$R2")"
printf '# Notes\n' > "$R2/NOTES.markdown"
printf 'Title\n=====\n' > "$R2/GUIDE.rst"
printf 'diagram\n' > "$R2/doc/notes.txt"
printf 'notices\n' > "$R2/THIRD_PARTY_NOTICES.md"
printf 'updated license\n' >> "$R2/LICENSE"
git -C "$R2" add .
git -C "$R2" commit -q -m "prose docs"
HEAD="$(git -C "$R2" rev-parse HEAD)"
assert_classify "pr_all_prose_variants_skip" "false" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R2"

# 3. doc/_readme/** and non-prose code/scripts under doc/ trigger code CI.
R3="$TMP_DIR/r3"
BASE="$(new_repo "$R3")"
printf 'changed\n' >> "$R3/doc/_readme/example.md"
git -C "$R3" add .
git -C "$R3" commit -q -m "readme example"
HEAD="$(git -C "$R3" rev-parse HEAD)"
assert_classify "pr_doc_readme_runs_ci" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R3"

R3B="$TMP_DIR/r3b"
BASE="$(new_repo "$R3B")"
printf 'package doc\n' > "$R3B/doc/foo.go"
git -C "$R3B" add doc/foo.go
git -C "$R3B" commit -q -m "doc go file"
HEAD="$(git -C "$R3B" rev-parse HEAD)"
assert_classify "pr_doc_go_file_runs_ci" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R3B"

R3C="$TMP_DIR/r3c"
BASE="$(new_repo "$R3C")"
printf '#!/usr/bin/env bash\necho ok\n' > "$R3C/doc/x.sh"
git -C "$R3C" add doc/x.sh
git -C "$R3C" commit -q -m "doc shell file"
HEAD="$(git -C "$R3C" rev-parse HEAD)"
assert_classify "pr_doc_shell_file_runs_ci" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R3C"

# 4. testdata/**/*.md triggers code CI.
R4="$TMP_DIR/r4"
BASE="$(new_repo "$R4")"
printf 'changed\n' >> "$R4/pkg/testdata/sample.md"
git -C "$R4" add .
git -C "$R4" commit -q -m "testdata md"
HEAD="$(git -C "$R4" rev-parse HEAD)"
assert_classify "pr_testdata_md_runs_ci" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R4"

# 5. Deleting a doc file triggers code CI.
R5="$TMP_DIR/r5"
BASE="$(new_repo "$R5")"
git -C "$R5" rm -q doc/guide.md
git -C "$R5" commit -q -m "delete doc"
HEAD="$(git -C "$R5" rev-parse HEAD)"
assert_classify "pr_doc_delete_runs_ci" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R5"

# 6. Mode change (chmod +x on README.md) triggers code CI.
R6="$TMP_DIR/r6"
BASE="$(new_repo "$R6")"
chmod +x "$R6/README.md"
git -C "$R6" add README.md
git -C "$R6" commit -q -m "chmod doc"
HEAD="$(git -C "$R6" rev-parse HEAD)"
assert_classify "pr_mode_change_runs_ci" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R6"

# 7. Mixed docs + Go code triggers code CI.
R7="$TMP_DIR/r7"
BASE="$(new_repo "$R7")"
printf 'more\n' >> "$R7/README.md"
printf 'func f() {}\n' >> "$R7/main.go"
git -C "$R7" add .
git -C "$R7" commit -q -m "mixed"
HEAD="$(git -C "$R7" rev-parse HEAD)"
assert_classify "pr_mixed_code_and_docs_runs_ci" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$HEAD" --repo "$R7"

# 8. Empty diff and invalid SHAs fail open (true).
assert_classify "pr_empty_diff_fail_open" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$BASE" --repo "$R7"
assert_classify "pr_bad_sha_fail_open" "true" --event-name pull_request --base-sha "0000000" --head-sha "1111111" --repo "$R7"
assert_classify "pr_missing_sha_fail_open" "true" --event-name pull_request --repo "$R7"

# 9. Validate all CI shell scripts with bash -n.
for sh in "$REPO_ROOT"/chore/ci_*.sh; do
  bash -n "$sh"
  echo "PASS [bash -n]: $(basename "$sh")"
done

# 10. Validate YAML syntax for all workflows and actions when PyYAML is available.
YAML_PY=""
for py in python3 /usr/bin/python3; do
  if command -v "$py" >/dev/null 2>&1 && "$py" -c 'import yaml' 2>/dev/null; then
    YAML_PY="$py"
    break
  fi
done
if [[ -n "$YAML_PY" ]]; then
  "$YAML_PY" - "$REPO_ROOT" <<'PYEOF'
import glob, os, sys, yaml
root = sys.argv[1]
paths = sorted(
    glob.glob(os.path.join(root, ".github/workflows/*.yml"))
    + glob.glob(os.path.join(root, ".github/actions/*/action.yml"))
)
for p in paths:
    with open(p, "r", encoding="utf-8") as fh:
        data = yaml.safe_load(fh)
    assert isinstance(data, dict), f"{p} did not parse to a YAML mapping"
    print(f"PASS [yaml]: {os.path.relpath(p, root)}")
ci_path = os.path.join(root, ".github/workflows/ci.yml")
with open(ci_path, "r", encoding="utf-8") as fh:
    ci_data = yaml.safe_load(fh)
jobs = ci_data.get("jobs", {})
gate_needs = set(jobs.get("ci-gate", {}).get("needs", []))
expected_needs = set(jobs.keys()) - {"ci-gate"}
assert gate_needs == expected_needs, f"ci-gate needs={sorted(gate_needs)} want={sorted(expected_needs)}"
print(f"PASS [ci-gate]: needs={sorted(gate_needs)}")
PYEOF
fi

echo "ALL CI PREPARE & WORKFLOW VALIDATION CHECKS PASSED"
