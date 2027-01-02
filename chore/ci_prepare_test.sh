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

# 7b. Editing chore/ci_compat_std.sh triggers code CI (including macOS PR jobs).
R7B="$TMP_DIR/r7b"
BASE_7B="$(new_repo "$R7B")"
mkdir -p "$R7B/chore"
printf '#!/usr/bin/env bash\necho ok\n' > "$R7B/chore/ci_compat_std.sh"
git -C "$R7B" add chore/ci_compat_std.sh
git -C "$R7B" commit -q -m "ci script"
HEAD_7B="$(git -C "$R7B" rev-parse HEAD)"
assert_classify "pr_chore_ci_script_runs_ci" "true" --event-name pull_request --base-sha "$BASE_7B" --head-sha "$HEAD_7B" --repo "$R7B"

# 8. Empty diff and invalid SHAs fail open (true).
assert_classify "pr_empty_diff_fail_open" "true" --event-name pull_request --base-sha "$BASE" --head-sha "$BASE" --repo "$R7"
assert_classify "pr_bad_sha_fail_open" "true" --event-name pull_request --base-sha "0000000" --head-sha "1111111" --repo "$R7"
assert_classify "pr_missing_sha_fail_open" "true" --event-name pull_request --repo "$R7"

# 9. Validate all CI shell scripts with bash -n (and system /bin/bash on macOS).
for sh in "$REPO_ROOT"/chore/ci_*.sh; do
  bash -n "$sh"
  if [[ "$(uname -s)" == "Darwin" && -x /bin/bash ]]; then
    /bin/bash -n "$sh"
  fi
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
on_cfg = ci_data.get("on", ci_data.get(True, {}))
pr_types = set((on_cfg.get("pull_request") or {}).get("types") or [])
want_pr_types = {"opened", "synchronize", "reopened"}
assert pr_types == want_pr_types, f"pull_request.types={sorted(pr_types)} want={sorted(want_pr_types)}"
assert "ready_for_review" not in pr_types, "pull_request.types must not re-trigger CI on ready_for_review"
print(f"PASS [ci.yml pull_request.types]: {sorted(pr_types)}")
assert (ci_data.get("concurrency") or {}).get("cancel-in-progress") is True, (
    "ci.yml concurrency.cancel-in-progress must be true so superseded dev pushes do not pile up on macOS runners"
)
print("PASS [ci.yml concurrency]: cancel-in-progress=true")

jobs = ci_data.get("jobs", {})
gate_needs = set(jobs.get("ci-gate", {}).get("needs", []))
expected_needs = set(jobs.keys()) - {"ci-gate"}
assert gate_needs == expected_needs, f"ci-gate needs={sorted(gate_needs)} want={sorted(expected_needs)}"
print(f"PASS [ci-gate]: needs={sorted(gate_needs)}")

macos_jobs = sorted(k for k, v in jobs.items() if "macos" in str(v.get("runs-on", "")).lower())
assert macos_jobs == ["macos", "macos-gate"], f"ci.yml must split macOS into parallel macos + macos-gate jobs, got {macos_jobs}"
for mj in macos_jobs:
    mj_if = str(jobs.get(mj, {}).get("if", ""))
    assert mj_if == "needs.prepare.outputs.run_code_ci == 'true'", (
        f"{mj}.if must run by default on all code PRs and pushes without skipping Draft PRs: {mj_if!r}"
    )
    assert "draft" not in mj_if.lower(), f"{mj}.if must not skip Draft PRs: {mj_if!r}"
macos_run = "\n".join(str(s.get("run", "")) for s in jobs["macos"]["steps"])
macos_gate_run = "\n".join(str(s.get("run", "")) for s in jobs["macos-gate"]["steps"])
assert "ci_curated_gate.sh" not in macos_run, "macos package job must not also run curated gate (handled in parallel by macos-gate)"
assert "ci_curated_gate.sh" in macos_gate_run and "--mode unix" in macos_gate_run, (
    "macos-gate job must execute chore/ci_curated_gate.sh --mode unix"
)
assert "llgo-macos-ok" in macos_gate_run, "macos-gate job must execute native macOS smoke build/run"
print(f"PASS [macos split]: parallel macos (timeout={jobs['macos']['timeout-minutes']}m) + macos-gate (timeout={jobs['macos-gate']['timeout-minutes']}m)")

assert "linux-e2e" in jobs, "ci.yml must run TestE2E_* in parallel linux-e2e job to keep wall-clock <= 14m and e2b RSS bounded"
linux_e2e_run = "\n".join(str(s.get("run", "")) for s in jobs["linux-e2e"]["steps"])
assert "-run '^TestE2E_'" in linux_e2e_run and "-p 2 -parallel 4" in linux_e2e_run, (
    "linux-e2e must run -run '^TestE2E_' with bounded -p 2 -parallel 4 concurrency"
)
assert jobs["linux-e2e"].get("if") == "needs.prepare.outputs.run_code_ci == 'true'"
print(f"PASS [linux-e2e split]: parallel bounded-RSS E2E job (timeout={jobs['linux-e2e']['timeout-minutes']}m)")

assert "formal-models" not in jobs, "formal-models job must be folded into linux (no duplicate runner)"
linux_run = "\n".join(str(s.get("run", "")) for s in jobs["linux"]["steps"])
assert "TestFormal" in linux_run and "go test -json" in linux_run, (
    "linux job must fold zero-skip TestFormal audit over go test -json output"
)
assert "|| RC_RACE=$?" in linux_run and "|| RC_OVERLAY=$?" in linux_run, (
    "linux job must preserve go test exit status so failure diagnostics are printed before exiting"
)
print("PASS [linux formal audit]: formal-models folded into linux with go test -json zero-skip audit")

# Unit-test the embedded formal-audit Python script from linux job on synthetic go test -json logs.
import subprocess, tempfile
audit_marker = 'python3 - "$TMP_DIR/expected_formal.txt" "$RC_RACE"'
audit_start = linux_run.find(audit_marker)
assert audit_start != -1, "linux job missing formal audit python3 block"
py_start = linux_run.find("<<'PYEOF'\n", audit_start)
assert py_start != -1, "linux job missing formal audit PYEOF start"
py_start += len("<<'PYEOF'\n")
py_end = linux_run.find("\nPYEOF", py_start)
assert py_end != -1, "linux job missing formal audit PYEOF end"
audit_py = linux_run[py_start:py_end]

with tempfile.TemporaryDirectory() as td:
    exp_path = os.path.join(td, "expected.txt")
    with open(exp_path, "w", encoding="utf-8") as fh:
        fh.write("example.com/p1\tTestFormalA\nexample.com/p2\tTestFormalB\n")
    empty_log = os.path.join(td, "empty.json")
    open(empty_log, "w", encoding="utf-8").close()

    def run_audit(events, rcs=("0", "0")):
        log_path = os.path.join(td, "run.json")
        with open(log_path, "w", encoding="utf-8") as fh:
            for ev in events:
                fh.write(ev + "\n")
        return subprocess.run(
            [sys.executable, "-c", audit_py, exp_path, *rcs, log_path, empty_log],
            capture_output=True, text=True,
        )

    import json as _json
    p_ok = run_audit([
        _json.dumps({"Action": "pass", "Package": "example.com/p1", "Test": "TestFormalA"}),
        _json.dumps({"Action": "pass", "Package": "example.com/p1", "Elapsed": 0.1}),
        _json.dumps({"Action": "pass", "Package": "example.com/p2", "Test": "TestFormalB"}),
        _json.dumps({"Action": "pass", "Package": "example.com/p2", "Elapsed": 0.2}),
    ])
    assert p_ok.returncode == 0 and "PASS: formal verification audit" in p_ok.stdout, (
        f"formal audit pass case failed: rc={p_ok.returncode} out={p_ok.stdout} err={p_ok.stderr}"
    )

    p_skip = run_audit([
        _json.dumps({"Action": "pass", "Package": "example.com/p1", "Test": "TestFormalA"}),
        _json.dumps({"Action": "skip", "Package": "example.com/p2", "Test": "TestFormalB/sub"}),
        _json.dumps({"Action": "pass", "Package": "example.com/p2", "Test": "TestFormalB"}),
    ])
    assert p_skip.returncode != 0 and "skipped" in p_skip.stderr, (
        f"formal audit must reject skipped TestFormal subtest: rc={p_skip.returncode} err={p_skip.stderr}"
    )

    p_miss = run_audit([
        _json.dumps({"Action": "pass", "Package": "example.com/p1", "Test": "TestFormalA"}),
    ])
    assert p_miss.returncode != 0 and "missed expected tests" in p_miss.stderr, (
        f"formal audit must reject missing TestFormal test: rc={p_miss.returncode} err={p_miss.stderr}"
    )

    p_fail = run_audit([
        _json.dumps({"Action": "output", "Package": "example.com/p1", "Test": "TestOther", "Output": "boom-detail\n"}),
        _json.dumps({"Action": "fail", "Package": "example.com/p1", "Test": "TestOther"}),
        _json.dumps({"Action": "fail", "Package": "example.com/p1", "Elapsed": 0.1}),
    ], rcs=("1", "0"))
    assert p_fail.returncode != 0 and "boom-detail" in p_fail.stderr, (
        f"formal audit must preserve failing test output: rc={p_fail.returncode} err={p_fail.stderr}"
    )
print("PASS [linux formal audit unit tests]: pass, subtest-skip, missing-test, and failure-output verified")

gate_run = str(jobs["ci-gate"]["steps"][0]["run"])
assert "PR_DRAFT" not in str(jobs["ci-gate"]["steps"][0].get("env", {})) and "IS_DRAFT_PR" not in gate_run, (
    "ci-gate must not exempt Draft PRs from required jobs"
)
gate_cases = [
    ("draft_pr_macos_skipped_fail", 1, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "true",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "skipped", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("draft_pr_macos_gate_skipped_fail", 1, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "true",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "success", "MACOS_GATE_RESULT": "skipped",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("draft_pr_all_success_pass", 0, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "true",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "success", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("draft_pr_macos_failure_fail", 1, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "true",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "failure", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("draft_pr_macos_gate_failure_fail", 1, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "true",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "success", "MACOS_GATE_RESULT": "failure",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("draft_pr_linux_failure_fail", 1, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "true",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "failure", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "success", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("draft_pr_linux_e2e_failure_fail", 1, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "true",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "failure", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "success", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("draft_pr_windows_gate_failure_fail", 1, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "true",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "success", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "failure",
        "LEAN4_RESULT": "success",
    }),
    ("ready_pr_macos_skipped_fail", 1, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "false",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "skipped", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("ready_pr_all_success_pass", 0, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "false",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "success", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("push_dev_macos_skipped_fail", 1, {
        "EVENT_NAME": "push", "PR_DRAFT": "",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "skipped", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("push_dev_all_success_pass", 0, {
        "EVENT_NAME": "push", "PR_DRAFT": "",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "true",
        "LINUX_RESULT": "success", "LINUX_E2E_RESULT": "success", "LINUX_GATE_RESULT": "success",
        "MACOS_RESULT": "success", "MACOS_GATE_RESULT": "success",
        "WINDOWS_RESULT": "success", "WINDOWS_GATE_RESULT": "success",
        "LEAN4_RESULT": "success",
    }),
    ("doc_only_pr_all_skipped_pass", 0, {
        "EVENT_NAME": "pull_request", "PR_DRAFT": "false",
        "PREPARE_RESULT": "success", "RUN_CODE_CI": "false",
        "LINUX_RESULT": "skipped", "LINUX_E2E_RESULT": "skipped", "LINUX_GATE_RESULT": "skipped",
        "MACOS_RESULT": "skipped", "MACOS_GATE_RESULT": "skipped",
        "WINDOWS_RESULT": "skipped", "WINDOWS_GATE_RESULT": "skipped",
        "LEAN4_RESULT": "skipped",
    }),
]
for name, want_rc, env_overrides in gate_cases:
    env = os.environ.copy()
    env.update(env_overrides)
    proc = subprocess.run(["bash", "-c", gate_run], env=env, capture_output=True, text=True)
    assert proc.returncode == want_rc, f"ci-gate [{name}]: rc={proc.returncode} want={want_rc}\nstdout={proc.stdout}\nstderr={proc.stderr}"
    print(f"PASS [ci-gate {name}]: rc={proc.returncode}")

# Verify macOS, Windows, and Linux all discover packages cleanly via go list ./... (no hardcoded package exclusions).
for jname in ("linux", "linux-e2e", "macos", "windows"):
    jrun = "\n".join(str(s.get("run", "")) for s in jobs[jname]["steps"])
    assert "<(go list ./... | grep -v '^github.com/xgo-dev/llgo/dev/')" in jrun, (
        f"{jname} job must discover packages via go list ./... excluding only dev/"
    )
    assert "case \"$line\" in" not in jrun, f"{jname} job must not hardcode a package exclusion case loop"
win_run = "\n".join(str(s.get("run", "")) for s in jobs["windows"]["steps"])
win_gate_run = "\n".join(str(s.get("run", "")) for s in jobs["windows-gate"]["steps"])
assert "--stage fast" in win_run and "--stage curated" in win_gate_run, (
    "windows and windows-gate must together cover --stage fast and --stage curated"
)
assert "ORDERED_PKGS" in win_run and "Windows package ordering mismatch" in win_run, (
    "windows job must apply fail-closed LPT package ordering"
)
setup_go_raw = open(os.path.join(root, ".github/actions/setup-go/action.yml"), encoding="utf-8").read()
assert "Add-MpPreference -ExclusionPath" in setup_go_raw, (
    "setup-go must configure best-effort Windows Defender exclusions on Windows runners"
)
setup_clang_raw = open(os.path.join(root, ".github/actions/setup-clang/action.yml"), encoding="utf-8").read()
assert "llgo-llvm-slim-" in setup_clang_raw and "llgo-llvm-archives" not in setup_clang_raw, (
    "setup-clang must cache the extracted slim Windows LLVM directory rather than re-extracting the .tar.xz archive"
)
assert '"llvm-config.exe"' in setup_clang_raw and "llvm-config --version" in setup_clang_raw, (
    "setup-clang must keep and verify llvm-config.exe in the slim Windows toolchain"
)
print("PASS [package discovery, windows LPT & defender/slim-llvm]: verified")

# 11. Validate compat.yml workflow invariants and sharded compat runners.
compat_path = os.path.join(root, ".github/workflows/compat.yml")
with open(compat_path, "r", encoding="utf-8") as fh:
    compat_data = yaml.safe_load(fh)
compat_on = compat_data.get("on", compat_data.get(True, {}))
compat_pr = compat_on.get("pull_request") or {}
assert compat_pr.get("branches") == ["dev"], f"compat.yml pull_request.branches={compat_pr.get('branches')!r} want ['dev']"
compat_pr_types = set(compat_pr.get("types") or [])
assert compat_pr_types == want_pr_types, f"compat.yml pull_request.types={sorted(compat_pr_types)} want={sorted(want_pr_types)}"
assert "ready_for_review" not in compat_pr_types, "compat.yml pull_request.types must not include ready_for_review"
compat_conc = compat_data.get("concurrency") or {}
assert "pull_request" in str(compat_conc.get("cancel-in-progress", "")) and "push" in str(compat_conc.get("cancel-in-progress", "")), (
    f"compat.yml concurrency.cancel-in-progress must cancel both push and pull_request: {compat_conc!r}"
)
print(f"PASS [compat.yml PR alignment]: pull_request branches=['dev'], types={sorted(compat_pr_types)}, concurrency aligned")

suite_opts = set(
    ((compat_on.get("workflow_dispatch") or {}).get("inputs") or {})
    .get("suite", {})
    .get("options")
    or []
)
required_suites = {"all", "std", "tsan", "goroot", "windows", "extras", "arm64", "embedded-wasm", "self-host"}
assert required_suites.issubset(suite_opts), f"compat.yml missing suite options: {sorted(required_suites - suite_opts)}"
print(f"PASS [compat.yml suites]: {sorted(suite_opts)}")

compat_jobs = compat_data.get("jobs", {})
prep_out = compat_jobs["prepare"].get("outputs") or {}
assert "run_code_ci" in prep_out and "suite" in prep_out, f"compat.yml prepare outputs missing run_code_ci/suite: {prep_out}"
prep_run = "\n".join(str(s.get("run", "")) for s in compat_jobs["prepare"]["steps"])
assert "ci_prepare_classify.sh" in prep_run and "suite=none" in prep_run, (
    "compat.yml prepare must call ci_prepare_classify.sh and set suite=none on doc-only PRs"
)
assert "linux-arm64" not in compat_jobs, "linux-arm64 must be split into parallel linux-arm64-packages and linux-arm64-gate"
for arm_job in ("linux-arm64-packages", "linux-arm64-gate"):
    assert arm_job in compat_jobs, f"compat.yml missing {arm_job}"
    assert compat_jobs[arm_job].get("if") == "needs.prepare.outputs.suite == 'all' || needs.prepare.outputs.suite == 'arm64'", (
        f"{arm_job}.if unexpected: {compat_jobs[arm_job].get('if')!r}"
    )
    assert compat_jobs[arm_job].get("runs-on") == "ubuntu-24.04-arm", f"{arm_job} must run on ubuntu-24.04-arm"
print("PASS [compat.yml linux-arm64 split]: parallel linux-arm64-packages + linux-arm64-gate verified")

compat_gate = compat_jobs.get("compat-gate") or {}
assert compat_gate.get("name") == "Full Compatibility gate", f"unexpected compat-gate name: {compat_gate.get('name')!r}"
assert compat_gate.get("if") == "always()", f"compat-gate.if must be always(), got {compat_gate.get('if')!r}"
compat_gate_needs = set(compat_gate.get("needs") or [])
want_compat_gate_needs = set(compat_jobs.keys()) - {"compat-gate"}
assert compat_gate_needs == want_compat_gate_needs, (
    f"compat-gate needs={sorted(compat_gate_needs)} want={sorted(want_compat_gate_needs)}"
)
compat_gate_run = str(compat_gate["steps"][0]["run"])
compat_gate_base = {
    "EVENT_NAME": "pull_request",
    "PREPARE_RESULT": "success",
    "RUN_CODE_CI": "true",
    "SUITE": "all",
    "COMPAT_STD_RESULT": "success",
    "COMPAT_TSAN_RESULT": "success",
    "COMPAT_GOROOT_RESULT": "success",
    "COMPAT_EXTRAS_RESULT": "success",
    "WINDOWS_STD_RESULT": "success",
    "WINDOWS_GOROOT_E2E_RESULT": "success",
    "LINUX_ARM64_PACKAGES_RESULT": "success",
    "LINUX_ARM64_GATE_RESULT": "success",
    "EMBEDDED_WASM_RESULT": "success",
    "SELF_HOST_RESULT": "success",
    "MACOS_COMPAT_RESULT": "skipped",
}
compat_gate_cases = [
    ("pr_all_required_success_pass", 0, {}),
    ("pr_tsan_failure_fail", 1, {"COMPAT_TSAN_RESULT": "failure"}),
    ("pr_goroot_skipped_fail", 1, {"COMPAT_GOROOT_RESULT": "skipped"}),
    ("pr_arm64_gate_skipped_fail", 1, {"LINUX_ARM64_GATE_RESULT": "skipped"}),
    ("pr_cancelled_fail", 1, {"SELF_HOST_RESULT": "cancelled"}),
    ("pr_doc_only_skip_pass", 0, {
        "RUN_CODE_CI": "false", "SUITE": "none",
        "COMPAT_STD_RESULT": "skipped", "COMPAT_TSAN_RESULT": "skipped",
        "COMPAT_GOROOT_RESULT": "skipped", "COMPAT_EXTRAS_RESULT": "skipped",
        "WINDOWS_STD_RESULT": "skipped", "WINDOWS_GOROOT_E2E_RESULT": "skipped",
        "LINUX_ARM64_PACKAGES_RESULT": "skipped", "LINUX_ARM64_GATE_RESULT": "skipped",
        "EMBEDDED_WASM_RESULT": "skipped", "SELF_HOST_RESULT": "skipped",
    }),
    ("schedule_macos_skipped_fail", 1, {"EVENT_NAME": "schedule", "MACOS_COMPAT_RESULT": "skipped"}),
    ("schedule_all_including_macos_pass", 0, {"EVENT_NAME": "schedule", "MACOS_COMPAT_RESULT": "success"}),
]
for name, want_rc, overrides in compat_gate_cases:
    env = os.environ.copy()
    env.update(compat_gate_base)
    env.update(overrides)
    proc = subprocess.run(["bash", "-c", compat_gate_run], env=env, capture_output=True, text=True)
    assert proc.returncode == want_rc, (
        f"compat-gate [{name}]: rc={proc.returncode} want={want_rc}\nstdout={proc.stdout}\nstderr={proc.stderr}"
    )
print(f"PASS [compat-gate]: needs={sorted(compat_gate_needs)} and {len(compat_gate_cases)} evaluation cases verified")
assert compat_jobs["compat-std"]["strategy"]["matrix"]["shard"] == [1, 2, 3, 4], "compat-std must have 4 shards"
assert compat_jobs["windows-std"]["strategy"]["matrix"]["shard"] == [1, 2, 3], "windows-std must have 3 shards"
goroot_inc = compat_jobs["compat-goroot"]["strategy"]["matrix"]["include"]
assert len(goroot_inc) == 5, f"compat-goroot must have 5 shards, got {len(goroot_inc)}"
assert {e["profile"] for e in goroot_inc} == {"compile-errorcheck-nonrun", "run-shard"}
run_shards = sorted((e["shard"], e["shards"]) for e in goroot_inc if e["profile"] == "run-shard")
assert run_shards == [(1, 4), (2, 4), (3, 4), (4, 4)], f"unexpected compat-goroot run shards: {run_shards}"
assert compat_jobs["compat-goroot"]["if"] == "needs.prepare.outputs.suite == 'all' || needs.prepare.outputs.suite == 'goroot'", (
    f"compat-goroot must run on default all and suite=goroot runs, got {compat_jobs['compat-goroot'].get('if')!r}"
)
win_goroot_job = compat_jobs["windows-goroot-e2e"]
assert win_goroot_job["if"] == "needs.prepare.outputs.suite == 'all' || needs.prepare.outputs.suite == 'windows' || needs.prepare.outputs.suite == 'goroot'", (
    f"windows-goroot-e2e.if must cover all, windows, and goroot suites, got {win_goroot_job.get('if')!r}"
)
win_goroot_step = next(s for s in win_goroot_job["steps"] if "ci_compat_goroot.sh" in str(s.get("run", "")))
assert (win_goroot_step.get("env") or {}).get("SUITE") == "${{ needs.prepare.outputs.suite }}", (
    "windows-goroot-e2e must pass SUITE env to gate ci_compat_goroot.sh"
)
win_goroot_run = str(win_goroot_step.get("run", ""))
assert 'if [[ "${SUITE:-}" != "goroot" ]]; then' in win_goroot_run, (
    "windows-goroot-e2e must run ci_compat_extras.sh when SUITE != goroot"
)
assert 'if [[ "${SUITE:-}" == "goroot" ]]; then' in win_goroot_run, (
    "windows-goroot-e2e must gate ci_compat_goroot.sh behind SUITE == goroot"
)
print("PASS [compat.yml matrices & goroot gating]: compat-std=4, compat-goroot=5 (all+goroot, required in gate), windows-std=3, windows-goroot-e2e gated")

# Verify blocking promotions (no continue-on-error on self-host or embedded-wasm WASI smoke).
assert not compat_jobs["self-host"].get("continue-on-error"), "self-host must be blocking (no continue-on-error)"
for step in compat_jobs["embedded-wasm"]["steps"]:
    assert not step.get("continue-on-error"), f"embedded-wasm step {step.get('name')!r} must be blocking"
compat_raw = open(compat_path, encoding="utf-8").read()
assert "mindepth 1 -delete" not in compat_raw, "compat.yml must not wipe LLGO_CACHE before push runs (breaks PR/push parity)"
assert "ci_prune_cache.sh" in compat_raw, "compat.yml must prune stale push cache via chore/ci_prune_cache.sh after runs"
embed_wasm_run = "\n".join(str(s.get("run", "")) for s in compat_jobs["embedded-wasm"]["steps"])
assert "-parallel 4 -run \"$PATTERN\"" in embed_wasm_run, (
    "compat.yml embedded-wasm must bound TestE2E_(Embedded|Wasm) to -parallel 4 on e2b sandboxes"
)
print("PASS [compat.yml blocking, cache parity & embedded-wasm -parallel 4]: verified")

# Verify executable parity suite invocations (ignoring comments, echo logs, and summary rows)
# in ci_compat_extras.sh and ci_compat_targets.sh, and verify no stale -deadcodedrop note.
def extract_exec_commands(text):
    cmds = []
    cur = ""
    for raw in text.splitlines():
        s = raw.strip()
        if not cur:
            if not s or s.startswith("#"):
                continue
        if s.endswith("\\"):
            cur += s[:-1].strip() + " "
            continue
        cur += s
        line = cur.strip()
        cur = ""
        if not line or line.startswith("#"):
            continue
        if line.startswith(("echo ", "printf ", "SUMMARY_ROWS+=")):
            continue
        cmds.append(" ".join(line.split()))
    if cur.strip():
        cmds.append(" ".join(cur.strip().split()))
    return cmds

assert extract_exec_commands("# test/sizebuild/runtest.py --target native\necho \"--target wasi\"\nSUMMARY_ROWS+=(\"dev/test_helloworld.sh\")\n") == [], (
    "extract_exec_commands must ignore comments, echo logs, and SUMMARY_ROWS"
)
extras_raw = open(os.path.join(root, "chore/ci_compat_extras.sh"), encoding="utf-8").read()
targets_raw = open(os.path.join(root, "chore/ci_compat_targets.sh"), encoding="utf-8").read()
assert "-deadcodedrop" not in extras_raw, "ci_compat_extras.sh must not retain stale -deadcodedrop note"
extras_cmds = extract_exec_commands(extras_raw)
targets_cmds = extract_exec_commands(targets_raw)

def assert_has_cmd(cmds, label, required_tokens):
    for cmd in cmds:
        if all(tok in cmd for tok in required_tokens):
            return
    raise AssertionError(f"{label} missing executable invocation matching {required_tokens!r}")

for tokens in (
    ('"$PYTHON_BIN"', '"$REPO_ROOT/test/sizebuild/runtest.py"', "--target native", "--llgo", "--cache-dir"),
    ("LLGO_HELLO_EMBED=0", "bash", '"$REPO_ROOT/dev/test_helloworld.sh"', "1.24"),
    ("bash", '"$REPO_ROOT/dev/test_std_buildmodes.sh"', "./test/std/strings", "./test/std/bytes"),
    ("bash", '"$REPO_ROOT/dev/test_runtime_go_versions.sh"'),
    ("bash", '"$REPO_ROOT/doc/_readme/scripts/check_std_cover.sh"'),
    ("bash", '"$REPO_ROOT/test/debug/native/runtest.sh"'),
    ("bash", '"$REPO_ROOT/dev/test_darwin_arm64_lto.sh"'),
):
    assert_has_cmd(extras_cmds, "ci_compat_extras.sh", tokens)

for tokens in (
    ("bash", '"$REPO_ROOT/dev/test_helloworld.sh"', "1.24"),
    ('"$PYTHON_BIN"', '"$REPO_ROOT/test/sizebuild/runtest.py"', "--target emscripten", "--llgo", "--cache-dir"),
    ('"$PYTHON_BIN"', '"$REPO_ROOT/test/sizebuild/runtest.py"', "--target wasi", "--llgo", "--cache-dir"),
    ('"$PYTHON_BIN"', '"$REPO_ROOT/test/sizebuild/runtest.py"', "--target cortex-m-mps2", "--llgo", "--cache-dir"),
    ('"$PYTHON_BIN"', '"$REPO_ROOT/test/sizebuild/runtest.py"', "--target esp32c3", "--llgo", "--cache-dir"),
):
    assert_has_cmd(targets_cmds, "ci_compat_targets.sh", tokens)

assert "pending bare-metal syscall.Timespec" not in extras_raw, (
    "ci_compat_extras.sh must not retain stale deferred bare-metal sizebuild note"
)

assert '"${WASMTIME:-}"' in targets_raw and '"${WASMER:-}"' in targets_raw, (
    "ci_compat_targets.sh WASI guard must honor explicit WASMTIME and WASMER env vars"
)
print("PASS [compat parity wiring]: executable invocations in ci_compat_extras.sh and ci_compat_targets.sh verified")

# Verify compat-tsan Linux concurrency gate wiring and package list.
tsan_job = compat_jobs["compat-tsan"]
assert tsan_job["name"] == "Compatibility TSan concurrency (Linux)", f"unexpected compat-tsan name: {tsan_job.get('name')!r}"
assert tsan_job["if"] == "needs.prepare.outputs.suite == 'all' || needs.prepare.outputs.suite == 'tsan'", (
    f"compat-tsan.if must cover all and tsan suites, got {tsan_job.get('if')!r}"
)
assert not tsan_job.get("continue-on-error"), "compat-tsan must be blocking"
tsan_run = "\n".join(str(s.get("run", "")) for s in tsan_job["steps"])
assert "ci_compat_tsan.sh" in tsan_run, "compat-tsan job must invoke chore/ci_compat_tsan.sh"
tsan_list = [
    l.strip()
    for l in subprocess.run(
        ["bash", os.path.join(root, "chore/ci_compat_tsan.sh"), "--list-only"],
        capture_output=True, text=True, check=True,
    ).stdout.splitlines()
    if l.strip()
]
want_tsan_pkgs = [
    "./std/sync/atomic",
    "./std/context",
    "./std/sync",
    "./std/runtime",
    "./go/sched",
    "./go/concurrency",
    "./go/multicore",
]
assert tsan_list == want_tsan_pkgs, f"ci_compat_tsan.sh --list-only={tsan_list}, want {want_tsan_pkgs}"
tsan_script = open(os.path.join(root, "chore/ci_compat_tsan.sh"), encoding="utf-8").read()
assert "./go/concurrency" in tsan_script and "-cpu=1,4 -count=2" in tsan_script, (
    "ci_compat_tsan.sh must run ./go/concurrency with -cpu=1,4 -count=2"
)
assert "./go/sched" in tsan_script and "-cpu=1,4 -count=1" in tsan_script, (
    "ci_compat_tsan.sh must run ./go/sched with -cpu=1,4 -count=1"
)
curated_script = open(os.path.join(root, "chore/ci_curated_gate.sh"), encoding="utf-8").read()
assert "-O0 -cpu=1,4 -count=2" in curated_script and "GOGC=10" in curated_script and "-O2 -cpu=1,4 -count=2" in curated_script, (
    "ci_curated_gate.sh must run ./go/concurrency at -O0 and -O2 GOGC=10 with -cpu=1,4 -count=2"
)
assert "-race -cpu=1,4 -count=1" in curated_script and "Darwin" in curated_script and "arm64" in curated_script, (
    "ci_curated_gate.sh must run macOS arm64 TSan -race -cpu=1,4 on ./go/concurrency"
)
arm64_gate_run = "\n".join(str(s.get("run", "")) for s in compat_jobs["linux-arm64-gate"]["steps"])
assert "-race -cpu=1,4" in arm64_gate_run and "./go/concurrency ./go/sched" in arm64_gate_run, (
    "compat.yml linux-arm64-gate must run ARM64 TSan -race -cpu=1,4 on ./go/concurrency ./go/sched"
)
print(f"PASS [compat-tsan & high-density concurrency gates]: wired in compat.yml, ci_compat_tsan.sh ({len(tsan_list)} pkgs), ci_curated_gate.sh, and linux-arm64-gate")

# Verify minimal macOS runner policy: no macOS job runs on push or pull_request, and no macOS matrix fan-out.
for jname, jcfg in compat_jobs.items():
    runs_on = str(jcfg.get("runs-on", ""))
    if "macos" in runs_on.lower():
        jif = str(jcfg.get("if", ""))
        assert "schedule" in jif and "workflow_dispatch" in jif and "push" not in jif and "pull_request" not in jif, (
            f"macOS job {jname!r} must only run on schedule/workflow_dispatch (never push or pull_request): {jif!r}"
        )
        assert "matrix" not in (jcfg.get("strategy") or {}), (
            f"macOS job {jname!r} must not fan out a matrix"
        )
print("PASS [compat.yml macOS policy]: zero macOS jobs on push/pull_request, no macOS matrix fan-out")

# Verify ci_compat_goroot.sh --print-xfail produces valid YAML with zero duplicates and zero overlap with notapplicable.yaml.
xfail_proc = subprocess.run(
    ["bash", os.path.join(root, "chore/ci_compat_goroot.sh"), "--print-xfail"],
    capture_output=True, text=True, check=True,
)
merged_xfail = yaml.safe_load(xfail_proc.stdout)
assert isinstance(merged_xfail, dict) and isinstance(merged_xfail.get("xfails"), list)
assert isinstance(merged_xfail.get("timeouts"), list) and len(merged_xfail["timeouts"]) > 0
with open(os.path.join(root, "test/goroot/notapplicable.yaml"), "r", encoding="utf-8") as fh:
    na_data = yaml.safe_load(fh)
na_keys = {(e.get("directive", ""), e.get("case", "")) for e in (na_data.get("not_applicable") or [])}
seen_xf = set()
for entry in merged_xfail["xfails"]:
    key = (
        entry.get("directive", ""),
        entry.get("case", ""),
        entry.get("platform", ""),
        entry.get("version", ""),
    )
    assert key not in seen_xf, f"duplicate goroot xfail entry: {key}"
    seen_xf.add(key)
    na_key = (entry.get("directive", ""), entry.get("case", ""))
    assert na_key not in na_keys, f"goroot xfail overlaps notapplicable.yaml: {na_key}"
print(f"PASS [compat goroot xfail overlay]: {len(seen_xf)} xfails, zero duplicates, zero notapplicable overlap")

# Verify ci_compat_std.sh deterministic shard coverage across Unix (4 shards) and Windows (3 shards),
# plus intentionally empty shard handling (using system /bin/bash on macOS to cover Bash 3.2).
STD_SHARD_BASH = "/bin/bash" if (sys.platform == "darwin" and os.access("/bin/bash", os.X_OK)) else "bash"

def check_std_sharding(mode, shards, goos, expected_excluded):
    all_assigned = []
    for s in range(1, shards + 1):
        cmd = [
            STD_SHARD_BASH, os.path.join(root, "chore/ci_compat_std.sh"),
            "--mode", mode, "--shard", str(s), "--shards", str(shards), "--list-only",
        ]
        if s == shards:
            cmd.append("--with-multicore")
        env = os.environ.copy()
        env["GOOS"] = goos
        env["GOARCH"] = "amd64"
        env["GOWORK"] = "off"
        out = subprocess.run(cmd, env=env, capture_output=True, text=True, check=True).stdout.splitlines()
        pkgs = [l.strip() for l in out if l.strip().startswith("./")]
        solos = [l.strip() for l in out if l.strip().startswith("SOLO ")]
        assert "./go/multicore" not in pkgs, f"{mode} shard {s} mixed ./go/multicore into concurrent batch"
        if s == shards:
            assert solos == ["SOLO ./go/multicore"], f"{mode} final shard missing SOLO ./go/multicore: {solos}"
        assert len(pkgs) > 0, f"{mode} shard {s} is empty"
        all_assigned.extend(pkgs)

    assert len(all_assigned) == len(set(all_assigned)), f"{mode} sharding has duplicate packages"
    assigned_set = set(all_assigned)

    env = os.environ.copy()
    env["GOOS"] = goos
    env["GOARCH"] = "amd64"
    env["GOWORK"] = "off"
    std_raw = subprocess.run(
        ["go", "list", "-tags", "llgo", "./std/..."],
        cwd=os.path.join(root, "test"), env=env, capture_output=True, text=True, check=True,
    ).stdout.splitlines()
    std_all = {"./" + l.strip().removeprefix("github.com/xgo-dev/llgo/test/") for l in std_raw if l.strip()}
    expected_std = std_all - expected_excluded
    actual_std = {p for p in assigned_set if p.startswith("./std/")}
    assert actual_std == expected_std, (
        f"{mode} test/std mismatch: missing={sorted(expected_std - actual_std)} extra={sorted(actual_std - expected_std)}"
    )
    if mode == "windows":
        assert "./windows" in assigned_set, "windows mode must include ./windows"
    else:
        assert "./std/runtime/abicall" in assigned_set, "unix mode must include ./std/runtime/abicall"
        assert "./go/sched" in assigned_set, "unix mode must include ./go/sched"
    assert "./std/runtime/pprof" in assigned_set, f"{mode} mode must include ./std/runtime/pprof"

    empty_proc = subprocess.run(
        [
            STD_SHARD_BASH, os.path.join(root, "chore/ci_compat_std.sh"),
            "--mode", mode, "--shard", "500", "--shards", "500", "--list-only",
        ],
        env=env, capture_output=True, text=True,
    )
    assert empty_proc.returncode == 0 and empty_proc.stdout.strip() == "", (
        f"{mode} empty shard 500/500 failed under {STD_SHARD_BASH}: "
        f"rc={empty_proc.returncode} out={empty_proc.stdout!r} err={empty_proc.stderr!r}"
    )
    print(f"PASS [compat std sharding {mode}]: {shards} shards + empty shard ({STD_SHARD_BASH}), {len(actual_std)} std pkgs + {len(assigned_set) - len(actual_std)} non-std pkgs, zero dupes/drops")

check_std_sharding("unix", 4, "linux", set())
check_std_sharding("windows", 3, "windows", set())

# Also verify ci_compat_std.sh --mode windows when GOOS/GOARCH are unset (exercises env GOOS=windows path).
win_unset_env = os.environ.copy()
win_unset_env.pop("GOOS", None)
win_unset_env.pop("GOARCH", None)
win_unset_env["GOWORK"] = "off"
win_unset_proc = subprocess.run(
    [
        STD_SHARD_BASH, os.path.join(root, "chore/ci_compat_std.sh"),
        "--mode", "windows", "--list-only",
    ],
    env=win_unset_env, capture_output=True, text=True,
)
assert win_unset_proc.returncode == 0 and "./windows" in win_unset_proc.stdout.splitlines(), (
    f"windows mode with unset GOOS failed under {STD_SHARD_BASH}: "
    f"rc={win_unset_proc.returncode} err={win_unset_proc.stderr!r}"
)
print(f"PASS [compat std windows unset GOOS ({STD_SHARD_BASH})]: ./windows discovered cleanly")

# Verify native CGO_ENABLED=1 and CGO_ENABLED=0 `go list` under test/ never fail on non-cgo .c files.
for cgo_val in ("1", "0"):
    for list_args in (["go", "list", "./go/..."], ["go", "list", "-tags", "llgo", "./go/..."]):
        env = os.environ.copy()
        env["GOWORK"] = "off"
        env["CGO_ENABLED"] = cgo_val
        p = subprocess.run(list_args, cwd=os.path.join(root, "test"), env=env, capture_output=True, text=True)
        assert p.returncode == 0, f"{list_args} (CGO_ENABLED={cgo_val}) failed: {p.stderr}"
print("PASS [test/ go list cgo hygiene]: CGO_ENABLED=1 and CGO_ENABLED=0 clean")

# Verify release.yml structure, prepare metadata classification, and idempotent GitHub Release publishing.
release_path = os.path.join(root, ".github/workflows/release.yml")
with open(release_path, "r", encoding="utf-8") as fh:
    release_data = yaml.safe_load(fh)
release_on = release_data.get("on", release_data.get(True, {}))
wd_inputs = (release_on.get("workflow_dispatch") or {}).get("inputs") or {}
for req_in in ("tag", "publish", "skip_macos_verify"):
    assert req_in in wd_inputs, f"release.yml workflow_dispatch missing input {req_in!r}"
release_jobs = release_data.get("jobs", {})
pub_job = release_jobs["publish-release"]
assert "should_publish == 'true'" in str(pub_job.get("if", "")), (
    f"publish-release.if must check should_publish == 'true': {pub_job.get('if')!r}"
)
assert "xgo-dev/llgo" in str(pub_job.get("if", "")), (
    f"publish-release.if must restrict publishing to xgo-dev/llgo: {pub_job.get('if')!r}"
)
assert set(pub_job.get("needs", [])) == {"prepare", "build-artifacts", "verify-archives", "verify-linux-packages"}
print("PASS [release.yml structure]: workflow_dispatch inputs and publish-release gate verified")

prepare_script = release_jobs["prepare"]["steps"][0]["run"]
publish_step = next(s for s in pub_job["steps"] if s.get("id") == "gh_release")
publish_script = publish_step["run"]
bench_step = next(s for s in pub_job["steps"] if s.get("name") == "Request release benchmarks")
assert "steps.gh_release.outputs.created == 'true'" in str(bench_step.get("if", "")), (
    f"Request release benchmarks must only run when gh_release created a new release: {bench_step.get('if')!r}"
)

def run_release_prepare(extra_env):
    with tempfile.TemporaryDirectory() as td:
        gh_out = os.path.join(td, "github_output")
        open(gh_out, "w", encoding="utf-8").close()
        env = {
            "PATH": os.environ.get("PATH", ""),
            "GITHUB_OUTPUT": gh_out,
            "REPO_OWNER": "xgo-dev",
            "EVENT_NAME": "",
            "PR_DRAFT": "",
            "INPUT_TAG": "",
            "INPUT_PUBLISH": "",
            "INPUT_SKIP_MACOS": "",
            "DRY_RUN_VERSION": "",
            "GITHUB_REF": "",
            "GITHUB_REF_TYPE": "",
            "GITHUB_REF_NAME": "",
        }
        env.update(extra_env)
        proc = subprocess.run(["bash", "-c", prepare_script], env=env, capture_output=True, text=True)
        outputs = {}
        with open(gh_out, "r", encoding="utf-8") as fh:
            for line in fh:
                line = line.rstrip("\n")
                if "=" in line:
                    k, v = line.split("=", 1)
                    outputs[k] = v
        return proc.returncode, outputs, proc.stderr

# 1) Push stable tag
rc, out, err = run_release_prepare({
    "EVENT_NAME": "push",
    "GITHUB_REF_TYPE": "tag",
    "GITHUB_REF": "refs/tags/v1.2.0",
    "GITHUB_REF_NAME": "v1.2.0",
})
assert rc == 0, f"push stable failed: {err}"
assert out["is_tag"] == "true" and out["is_stable"] == "true" and out["should_publish"] == "true"
assert out["release_tag"] == "v1.2.0" and out["checkout_ref"] == "refs/tags/v1.2.0"
mat = _json.loads(out["verify_matrix"])
assert [m["os"] for m in mat] == ["linux", "darwin", "windows"]
assert mat[0]["runs_on"] == ["qiniu", "ubuntu-24.04-large"]

# 2) Push prerelease tag
rc, out, err = run_release_prepare({
    "EVENT_NAME": "push",
    "GITHUB_REF_TYPE": "tag",
    "GITHUB_REF": "refs/tags/v1.2.0-pre.0",
    "GITHUB_REF_NAME": "v1.2.0-pre.0",
})
assert rc == 0, f"push prerelease failed: {err}"
assert out["is_tag"] == "true" and out["is_stable"] == "false" and out["should_publish"] == "true"
assert out["release_tag"] == "v1.2.0-pre.0" and out["checkout_ref"] == "refs/tags/v1.2.0-pre.0"
assert [m["os"] for m in _json.loads(out["verify_matrix"])] == ["linux", "darwin", "windows"]

# 3) Draft PR skips macOS arm64; ready PR keeps macOS arm64
rc, out, err = run_release_prepare({"EVENT_NAME": "pull_request", "PR_DRAFT": "true"})
assert rc == 0 and out["is_tag"] == "false" and out["should_publish"] == "false"
assert [m["os"] for m in _json.loads(out["verify_matrix"])] == ["linux", "windows"]

rc, out, err = run_release_prepare({"EVENT_NAME": "pull_request", "PR_DRAFT": "false"})
assert rc == 0 and out["is_tag"] == "false" and out["should_publish"] == "false"
assert [m["os"] for m in _json.loads(out["verify_matrix"])] == ["linux", "darwin", "windows"]

# 4) workflow_dispatch dry-run on dev (empty tag)
rc, out, err = run_release_prepare({
    "EVENT_NAME": "workflow_dispatch",
    "GITHUB_REF_TYPE": "branch",
    "GITHUB_REF": "refs/heads/dev",
    "GITHUB_REF_NAME": "dev",
    "INPUT_PUBLISH": "false",
})
assert rc == 0 and out["is_tag"] == "false" and out["should_publish"] == "false" and out["checkout_ref"] == ""
assert [m["os"] for m in _json.loads(out["verify_matrix"])] == ["linux", "darwin", "windows"]

# 5) workflow_dispatch tag dry-run vs publish with optional skip_macos_verify
rc, out, err = run_release_prepare({
    "EVENT_NAME": "workflow_dispatch",
    "GITHUB_REF_TYPE": "branch",
    "GITHUB_REF": "refs/heads/dev",
    "INPUT_TAG": " v1.2.0-pre.0 ",
    "INPUT_PUBLISH": "false",
})
assert rc == 0 and out["is_tag"] == "true" and out["is_stable"] == "false" and out["should_publish"] == "false"
assert out["release_tag"] == "v1.2.0-pre.0" and out["checkout_ref"] == "refs/tags/v1.2.0-pre.0"
assert [m["os"] for m in _json.loads(out["verify_matrix"])] == ["linux", "darwin", "windows"]

rc, out, err = run_release_prepare({
    "EVENT_NAME": "workflow_dispatch",
    "GITHUB_REF_TYPE": "branch",
    "GITHUB_REF": "refs/heads/dev",
    "INPUT_TAG": "v1.2.0-pre.0",
    "INPUT_PUBLISH": "true",
    "INPUT_SKIP_MACOS": "true",
})
assert rc == 0 and out["is_tag"] == "true" and out["is_stable"] == "false" and out["should_publish"] == "true"
assert [m["os"] for m in _json.loads(out["verify_matrix"])] == ["linux", "windows"]

# 6) workflow_dispatch validation errors (publish without tag, bad tag format)
rc, _, err = run_release_prepare({
    "EVENT_NAME": "workflow_dispatch",
    "GITHUB_REF_TYPE": "branch",
    "GITHUB_REF": "refs/heads/dev",
    "INPUT_PUBLISH": "true",
})
assert rc != 0 and "requires a v* release tag" in err, f"expected publish-without-tag failure, got rc={rc} err={err!r}"

for bad_tag in ("dev", "1.2.0", "v1.2.0/../../bad", "v1.2.0..1"):
    rc, _, err = run_release_prepare({
        "EVENT_NAME": "workflow_dispatch",
        "INPUT_TAG": bad_tag,
    })
    assert rc != 0 and "Invalid release tag" in err, f"expected invalid tag rejection for {bad_tag!r}, got rc={rc}"

# 7) Fork uses standard ubuntu-24.04
rc, out, err = run_release_prepare({"EVENT_NAME": "pull_request", "REPO_OWNER": "forkuser"})
assert rc == 0 and _json.loads(out["linux_runner"]) == ["ubuntu-24.04"]
assert _json.loads(out["verify_matrix"])[0]["runs_on"] == ["ubuntu-24.04"]
print("PASS [release.yml prepare unit tests]: push, draft/ready PR, dispatch recovery, validation, and fork runners verified")

# 8) Unit-test Publish GitHub Release script with a stub gh binary.
def run_release_publish(release_exists, is_stable, tag, ver):
    with tempfile.TemporaryDirectory() as td:
        stub_dir = os.path.join(td, "bin")
        os.makedirs(stub_dir)
        log_file = os.path.join(td, "gh.log")
        gh_out = os.path.join(td, "github_output")
        open(gh_out, "w", encoding="utf-8").close()
        gh_stub = os.path.join(stub_dir, "gh")
        with open(gh_stub, "w", encoding="utf-8") as fh:
            fh.write(
                "#!/usr/bin/env bash\n"
                "set -eu\n"
                "printf '%s\\n' \"$*\" >> \"$GH_LOG\"\n"
                "if [[ \"$1 $2\" == 'release view' ]]; then\n"
                "  exit \"$GH_VIEW_RC\"\n"
                "fi\n"
                "exit 0\n"
            )
        os.chmod(gh_stub, 0o755)
        env = {
            "PATH": stub_dir + ":" + os.environ.get("PATH", ""),
            "GH_LOG": log_file,
            "GH_VIEW_RC": "0" if release_exists else "1",
            "GH_TOKEN": "fixture",
            "GITHUB_OUTPUT": gh_out,
            "TAG": tag,
            "VER": ver,
            "IS_STABLE": is_stable,
        }
        proc = subprocess.run(["bash", "-c", publish_script], env=env, capture_output=True, text=True)
        assert proc.returncode == 0, f"publish script failed: rc={proc.returncode} err={proc.stderr}"
        with open(log_file, "r", encoding="utf-8") as fh:
            cmds = [l.rstrip("\n") for l in fh]
        with open(gh_out, "r", encoding="utf-8") as fh:
            outs = dict(l.rstrip("\n").split("=", 1) for l in fh if "=" in l)
        return cmds, outs

cmds, outs = run_release_publish(True, "false", "v1.2.0-pre.0", "1.2.0-pre.0")
assert cmds[0] == "release view v1.2.0-pre.0"
assert cmds[1].startswith("release upload v1.2.0-pre.0 .dist/llgo1.2.0-pre.0.linux-amd64.tar.gz ")
assert cmds[1].endswith(" .dist/llgo1.2.0-pre.0.checksums.txt --clobber")
assert outs.get("created") == "false"

cmds, outs = run_release_publish(False, "false", "v1.2.0-pre.0", "1.2.0-pre.0")
assert cmds[0] == "release view v1.2.0-pre.0"
assert cmds[1].startswith("release create v1.2.0-pre.0 --generate-notes --verify-tag --prerelease .dist/llgo1.2.0-pre.0.linux-amd64.tar.gz ")
assert outs.get("created") == "true"

cmds, outs = run_release_publish(False, "true", "v1.2.0", "1.2.0")
assert cmds[0] == "release view v1.2.0"
assert cmds[1].startswith("release create v1.2.0 --generate-notes --verify-tag .dist/llgo1.2.0.linux-amd64.tar.gz ")
assert "--prerelease" not in cmds[1]
assert outs.get("created") == "true"
print("PASS [release.yml publish unit tests]: existing-release clobber upload, new prerelease create, and new stable create verified")

# 9) Verify PR/push cache parity in ci.yml (no pre-run push wipe; unique scopes; post-run ci_prune_cache.sh).
ci_raw = open(os.path.join(root, ".github/workflows/ci.yml"), encoding="utf-8").read()
assert "mindepth 1 -delete" not in ci_raw, "ci.yml must not wipe LLGO_CACHE before push runs (breaks PR/push parity)"
assert "ci_prune_cache.sh" in ci_raw, "ci.yml must prune stale push cache via chore/ci_prune_cache.sh after runs"
cache_scopes = []
want_cache_jobs = {"linux", "linux-e2e", "linux-gate", "macos", "macos-gate", "windows", "windows-gate"}
seen_cache_jobs = set()
for jname, jcfg in jobs.items():
    jrun = "\n".join(str(s.get("run", "")) for s in (jcfg.get("steps") or []))
    for st in jcfg.get("steps") or []:
        if st.get("uses") == "./.github/actions/setup-llgo-cache":
            seen_cache_jobs.add(jname)
            w = st.get("with") or {}
            cache_scopes.append(w.get("scope"))
            assert w.get("mode") == "${{ github.event_name == 'pull_request' && 'restore' || 'both' }}", (
                f"{jname} setup-llgo-cache mode must preserve PR/push parity, got {w.get('mode')!r}"
            )
            assert "ci_prune_cache.sh" in jrun, f"{jname} must prune stale push cache via ci_prune_cache.sh"
assert seen_cache_jobs == want_cache_jobs, f"cache jobs={sorted(seen_cache_jobs)} want={sorted(want_cache_jobs)}"
assert len(cache_scopes) == len(set(cache_scopes)), f"duplicate setup-llgo-cache scopes in ci.yml: {cache_scopes}"
with tempfile.TemporaryDirectory() as td:
    cdir = os.path.join(td, "cache")
    os.makedirs(os.path.join(cdir, "olddir"), exist_ok=True)
    os.makedirs(os.path.join(cdir, "newdir"), exist_ok=True)
    cc_bin = os.path.join(cdir, "crosscompile", "esp-clang-test", "bin")
    os.makedirs(cc_bin, exist_ok=True)
    # 1) A >1 MB crosscompile/ dir plus a small (<1 MB) stale file outside
    # crosscompile/ must NOT trigger pruning when MAX_MB=1.
    small_oldf = os.path.join(cdir, "olddir", "small-stale.bin")
    with open(small_oldf, "wb") as fh:
        fh.write(b"s" * 1024)
    cc_clang = os.path.join(cc_bin, "clang-23")
    with open(cc_clang, "wb") as fh:
        fh.write(b"c" * (2 * 1024 * 1024))
    os.symlink("clang-23", os.path.join(cc_bin, "clang"))
    mark = os.path.join(td, "cache.mark")
    open(mark, "wb").close()
    os.utime(small_oldf, (1700000000, 1700000000))
    os.utime(cc_clang, (1700000000, 1700000000))
    os.utime(mark, (1700000100, 1700000100))
    newf = os.path.join(cdir, "newdir", "fresh.bin")
    with open(newf, "wb") as fh:
        fh.write(b"y" * 1024)
    os.utime(newf, (1700000200, 1700000200))
    subprocess.run(["bash", os.path.join(root, "chore/ci_prune_cache.sh"), cdir, mark, "1"], check=True)
    assert os.path.exists(small_oldf), "large crosscompile/ must not trigger pruning when prunable cache is <= MAX_MB"
    assert os.path.exists(os.path.join(cc_bin, "clang")), "crosscompile toolchain files must be preserved"

    # 2) Adding a >1 MB stale file outside crosscompile/ pushes prunable size
    # over MAX_MB=1, pruning stale files while preserving fresh files and crosscompile/.
    oldf = os.path.join(cdir, "olddir", "stale.bin")
    with open(oldf, "wb") as fh:
        fh.write(b"x" * (2 * 1024 * 1024))
    os.utime(oldf, (1700000000, 1700000000))
    subprocess.run(["bash", os.path.join(root, "chore/ci_prune_cache.sh"), cdir, mark, "1"], check=True)
    assert not os.path.exists(small_oldf), "small stale file must be pruned once prunable cache exceeds threshold"
    assert not os.path.exists(oldf), "stale file must be pruned when over threshold"
    assert not os.path.exists(os.path.join(cdir, "olddir")), "empty stale dir must be pruned"
    assert os.path.exists(newf), "fresh file newer than mark must be preserved"
    assert os.path.exists(os.path.join(cc_bin, "clang")), "crosscompile toolchain files must never be pruned"
print("PASS [ci.yml cache parity & ci_prune_cache.sh]: verified")

# 10) Bash 3.2 compatibility & syntax check for every `shell: bash` run block in ci.yml.
import re as _re
bash_blocks = 0
for jname, jcfg in jobs.items():
    for idx, st in enumerate(jcfg.get("steps") or []):
        if st.get("shell") != "bash" or "run" not in st:
            continue
        bash_blocks += 1
        script = str(st["run"])
        step_label = f"{jname}.steps[{idx}]({st.get('name', '')})"
        # Bash 3.2 (macOS /bin/bash) rejects heredocs inside process substitutions (< <(... <<...)).
        for m in _re.finditer(r"<\s*<\(", script):
            rest = script[m.start():]
            # Find matching ')' for the process substitution at a conservative depth scan.
            depth = 0
            end_pos = len(rest)
            for pos in range(rest.index("("), len(rest)):
                ch = rest[pos]
                if ch == "(":
                    depth += 1
                elif ch == ")":
                    depth -= 1
                    if depth == 0:
                        end_pos = pos + 1
                        break
            chunk = rest[:end_pos]
            assert "<<" not in chunk, (
                f"{step_label} puts a heredoc inside process substitution (< <(...)), which breaks macOS Bash 3.2:\n{chunk[:200]}"
            )
        # Bare `trap 'rm -rf "$TMP_DIR"' EXIT` masks Bash 3.2 set -u failures with exit 0.
        assert "trap 'rm -rf \"$TMP_DIR\"' EXIT" not in script, (
            f"{step_label} must use cleanup() + STEP_OK EXIT trap so Bash 3.2 preserves non-zero exit codes"
        )
        if "trap cleanup EXIT" in script:
            assert "STEP_OK=0" in script and "STEP_OK=1" in script, (
                f"{step_label} cleanup trap must guard with STEP_OK=0 .. STEP_OK=1"
            )
        # Validate bash syntax via `bash -n` (and system `/bin/bash -n` on macOS).
        sanitized = _re.sub(r"\$\{\{[^}]*\}\}", "GA_EXPR", script)
        chk = subprocess.run(["bash", "-n"], input=sanitized, capture_output=True, text=True)
        assert chk.returncode == 0, f"{step_label} failed bash -n:\n{chk.stderr}"
        if sys.platform == "darwin" and os.access("/bin/bash", os.X_OK):
            chk32 = subprocess.run(["/bin/bash", "-n"], input=sanitized, capture_output=True, text=True)
            assert chk32.returncode == 0, f"{step_label} failed /bin/bash -n:\n{chk32.stderr}"
assert bash_blocks > 0
# Verify macos-gate includes a real system /bin/bash (Bash 3.2) regression check for chore/ci_compat_std.sh.
bash32_steps = [
    s for s in jobs["macos-gate"]["steps"]
    if "/bin/bash" in str(s.get("run", "")) and "ci_compat_std.sh" in str(s.get("run", ""))
]
assert len(bash32_steps) == 1, (
    f"macos-gate must have a dedicated system /bin/bash (Bash 3.2) ci_compat_std.sh regression step, found {len(bash32_steps)}"
)
bash32_run = str(bash32_steps[0].get("run", ""))
assert "/bin/bash --version" in bash32_run and "version 3.2." in bash32_run, (
    "macos-gate Bash 3.2 step must check system /bin/bash version 3.2 on Darwin"
)
assert "/bin/bash -n" in bash32_run and "chore/ci_*.sh" in bash32_run, (
    "macos-gate Bash 3.2 step must syntax-check chore/ci_*.sh with /bin/bash -n"
)
assert "--mode unix" in bash32_run and "--shards 4" in bash32_run and "--list-only" in bash32_run, (
    "macos-gate Bash 3.2 step must run ci_compat_std.sh unix sharding under /bin/bash"
)
assert "./go/sched" in bash32_run and "^\\./std/" in bash32_run, (
    "macos-gate Bash 3.2 step must verify ./go/sched and ./std/* across unix shards"
)
assert "--shard 500 --shards 500 --list-only" in bash32_run, (
    "macos-gate Bash 3.2 step must verify empty shard 500/500 exits 0 with empty output under /bin/bash"
)
if os.access("/bin/bash", os.X_OK):
    b32_proc = subprocess.run(
        ["/bin/bash", "-c", bash32_run],
        cwd=root,
        capture_output=True,
        text=True,
    )
    assert b32_proc.returncode == 0, (
        f"macos-gate Bash 3.2 regression step failed under /bin/bash: rc={b32_proc.returncode}\n"
        f"stdout={b32_proc.stdout}\nstderr={b32_proc.stderr}"
    )
print("PASS [macos-gate Bash 3.2 regression check]: wired in ci.yml and verified under /bin/bash")
# Verify fail-closed package count guards exist on macos, linux, and linux-e2e.
assert '"${#ORDERED_PKGS[@]}" -ne "${#PKGS[@]}"' in macos_run, "macos must assert ORDERED_PKGS count matches PKGS"
assert '"${#PKGS[@]}" -eq 0' in macos_run, "macos must fail closed when zero packages are discovered"
assert '"${#RACE_PKGS[@]}" -ne $((${#PKGS[@]} - 1))' in linux_run, "linux must assert RACE_PKGS count matches PKGS-1"
assert '"${#E2E_PKGS[@]}" -eq 0' in linux_e2e_run, "linux-e2e must fail closed when zero E2E packages are discovered"
# Verify Linux e2b OOM safeguards: bounded Pass 1 (-p 4 -parallel 4), Pass 2 (-parallel 4), and Pass 3 (keep GOMEMLIMIT).
assert "-race -buildvcs=false -count=1 -p 4 -parallel 4" in linux_run, "linux Pass 1 must bound -race concurrency to -p 4 -parallel 4"
assert "-parallel 4 -timeout 20m ./internal/runtime/overlay" in linux_run and "PASS2_PAR=8" not in linux_run, (
    "linux Pass 2 overlay must stay bounded at -parallel 4 on e2b sandboxes"
)
assert "unset GOMEMLIMIT" not in linux_run, "linux Pass 3 must keep GOMEMLIMIT bounded on e2b sandboxes"
print(f"PASS [ci.yml bash 3.2 compatibility & bash -n]: {bash_blocks} bash steps + fail-closed package guards + Linux e2b RSS bounds verified")
PYEOF
fi

# 12. Validate setup-clang/ubuntu_apt.py independently of PyYAML using stdlib Python 3.
APT_PY=""
for py in python3 /usr/bin/python3; do
  if command -v "$py" >/dev/null 2>&1; then
    APT_PY="$py"
    break
  fi
done
if [[ -z "$APT_PY" ]]; then
  echo "FAIL: python3 not found for setup-clang/ubuntu_apt.py regression check" >&2
  exit 1
fi
"$APT_PY" - "$REPO_ROOT" <<'PYEOF'
import os, subprocess, sys, tempfile
root = sys.argv[1]
with tempfile.TemporaryDirectory() as td:
    apt_dir = os.path.join(td, "apt")
    sources_dir = os.path.join(apt_dir, "sources.list.d")
    os.makedirs(sources_dir, exist_ok=True)
    ms_list = os.path.join(sources_dir, "microsoft-prod.list")
    ms_sources = os.path.join(sources_dir, "azure-cli.sources")
    mixed_list = os.path.join(sources_dir, "mixed.list")
    mixed_sources = os.path.join(sources_dir, "mixed.sources")
    llvm_list = os.path.join(sources_dir, "llvm.list")
    with open(ms_list, "w", encoding="utf-8") as fh:
        fh.write("deb https://packages.microsoft.com/ubuntu/24.04/prod noble main\n")
    with open(ms_sources, "w", encoding="utf-8") as fh:
        fh.write("Types: deb\nURIs: https://packages.microsoft.com/repos/azure-cli/\n")
    with open(mixed_list, "w", encoding="utf-8") as fh:
        fh.write(
            "deb https://packages.microsoft.com/ubuntu/24.04/prod noble main\n"
            "deb https://apt.llvm.org/noble/ llvm-toolchain-noble-23 main\n"
        )
    with open(mixed_sources, "w", encoding="utf-8") as fh:
        fh.write(
            "Types: deb\nURIs: https://packages.microsoft.com/ubuntu/24.04/prod\nSuites: noble\n\n"
            "Types: deb\nURIs: https://ports.ubuntu.com/ubuntu-ports/\nSuites: noble\n"
        )
    with open(llvm_list, "w", encoding="utf-8") as fh:
        fh.write("deb https://apt.llvm.org/noble/ llvm-toolchain-noble-23 main\n")
    subprocess.run(
        [sys.executable, os.path.join(root, ".github/actions/setup-clang/ubuntu_apt.py"), apt_dir, "arm64"],
        capture_output=True, text=True, check=True,
    )
    assert not os.path.exists(ms_list) and os.path.exists(ms_list + ".disabled"), "microsoft-prod.list must be disabled"
    assert not os.path.exists(ms_sources) and os.path.exists(ms_sources + ".disabled"), "azure-cli.sources must be disabled"
    assert os.path.exists(mixed_list) and not os.path.exists(mixed_list + ".disabled"), "mixed.list must stay active"
    mixed_list_text = open(mixed_list, encoding="utf-8").read()
    assert "packages.microsoft.com" not in mixed_list_text and "apt.llvm.org" in mixed_list_text, (
        f"mixed.list should drop only Microsoft entries: {mixed_list_text!r}"
    )
    assert os.path.exists(mixed_sources) and not os.path.exists(mixed_sources + ".disabled"), "mixed.sources must stay active"
    mixed_sources_text = open(mixed_sources, encoding="utf-8").read()
    assert "packages.microsoft.com" not in mixed_sources_text and "ports.ubuntu.com" in mixed_sources_text, (
        f"mixed.sources should drop only Microsoft stanza: {mixed_sources_text!r}"
    )
    assert os.path.exists(llvm_list) and not os.path.exists(llvm_list + ".disabled"), "llvm.list must remain active"
    conf = open(os.path.join(apt_dir, "apt.conf.d/80-llgo-downloads"), encoding="utf-8").read()
    assert 'APT::Update::Error-Mode "any";' in conf, "strict APT error mode must remain enabled"
print("PASS [setup-clang/ubuntu_apt.py]: strips only packages.microsoft.com across pure and mixed .list/.sources files")
PYEOF

echo "ALL CI PREPARE & WORKFLOW VALIDATION CHECKS PASSED"
