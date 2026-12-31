#!/usr/bin/env bash
# Sharded full GOROOT/test compatibility runner for LLGo CI (compat.yml).
#
# Usage:
#   chore/ci_compat_goroot.sh --llgo <path> [--cache-dir <dir>] [--mode auto|unix|windows] \
#     --profile <compile-errorcheck-nonrun|compile-errorcheck|nonrun|run-shard|windows-smoke|all> \
#     [--shard <1..N>] [--shards <N>] [--list-only] [--print-xfail]
#
# Profiles:
#   compile-errorcheck-nonrun : all compile (528) + errorcheck (656) + non-run runlike
#                               (buildrun, buildrundir, errorcheckandrundir, rundir, runindir, runoutput)
#   compile-errorcheck        : all compile + errorcheck across all GOROOT/test dirs
#   nonrun                    : all buildrun, buildrundir, errorcheckandrundir, rundir, runindir, runoutput
#   run-shard                 : shard K of N of all GOROOT/test run cases across all dirs
#   windows-smoke             : all compile + errorcheck across all dirs, plus root-dir (.) run cases
#   all                       : compile-errorcheck-nonrun followed by full run suite (single shard)
#
# Expectation gating:
#   Uses test/goroot/xfail.yaml and test/goroot/notapplicable.yaml directly as
#   the single source of truth so every remaining GOROOT/test case (~2208+) is a
#   hard zero-regression gate while still executing every xfail case.

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"
MODE="auto"
PROFILE="compile-errorcheck-nonrun"
SHARD=1
SHARDS=1
LIST_ONLY=0
PRINT_XFAIL=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --llgo)
      LLGO_BIN="$2"
      shift 2
      ;;
    --cache-dir)
      CACHE_DIR="$2"
      shift 2
      ;;
    --mode)
      MODE="$2"
      shift 2
      ;;
    --profile)
      PROFILE="$2"
      shift 2
      ;;
    --shard)
      SHARD="$2"
      shift 2
      ;;
    --shards)
      SHARDS="$2"
      shift 2
      ;;
    --list-only)
      LIST_ONLY=1
      shift
      ;;
    --print-xfail)
      PRINT_XFAIL=1
      shift
      ;;
    -h|--help)
      sed -n '2,23p' "$0"
      exit 0
      ;;
    *)
      echo "ci_compat_goroot.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

case "$PROFILE" in
  compile-errorcheck-nonrun|compile-errorcheck|nonrun|run-shard|windows-smoke|all) ;;
  *)
    echo "ci_compat_goroot.sh: invalid --profile: $PROFILE" >&2
    exit 2
    ;;
esac

if ! [[ "$SHARDS" =~ ^[0-9]+$ ]] || [[ "$SHARDS" -lt 1 ]]; then
  echo "ci_compat_goroot.sh: --shards must be a positive integer, got: $SHARDS" >&2
  exit 2
fi
if ! [[ "$SHARD" =~ ^[0-9]+$ ]] || [[ "$SHARD" -lt 1 ]] || [[ "$SHARD" -gt "$SHARDS" ]]; then
  echo "ci_compat_goroot.sh: --shard must be in 1..${SHARDS}, got: $SHARD" >&2
  exit 2
fi

if [[ "$MODE" == "auto" ]]; then
  case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*) MODE="windows" ;;
    *) MODE="unix" ;;
  esac
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export GOMEMLIMIT="${GOMEMLIMIT:-2GiB}"
export GOGC="${GOGC:-50}"
export GOWORK=off

# Emit effective xfail YAML (verbatim test/goroot/xfail.yaml; no dev overlay).
emit_merged_xfail_yaml() {
  local base_yaml="$REPO_ROOT/test/goroot/xfail.yaml"
  cat "$base_yaml"
}

WORK_TMP="$(mktemp -d)"
cleanup() {
  rm -rf "$WORK_TMP"
}
trap cleanup EXIT

if [[ "$PRINT_XFAIL" -eq 1 ]]; then
  emit_merged_xfail_yaml "$WORK_TMP/overlay.yaml"
  exit 0
fi

GOROOT_PATH="$(go env GOROOT)"

if [[ "$LIST_ONLY" -eq 1 ]]; then
  run_list() {
    local label="$1"
    shift
    echo "--- ${label} ---"
    (
      cd "$REPO_ROOT/test"
      go test -v -count=1 -run '^TestGoRootRunCases$' ./goroot -args \
        -goroot "$GOROOT_PATH" "$@" -list-cases
    ) | grep -E '^(total|[a-z]+)=[0-9]+$'
  }
  case "$PROFILE" in
    compile-errorcheck-nonrun)
      run_list "compile+errorcheck" -directive-mode coverage -directives compile,errorcheck
      run_list "nonrun" -directive-mode coverage -directives buildrun,buildrundir,errorcheckandrundir,rundir,runindir,runoutput
      ;;
    compile-errorcheck)
      run_list "compile+errorcheck" -directive-mode coverage -directives compile,errorcheck
      ;;
    nonrun)
      run_list "nonrun" -directive-mode coverage -directives buildrun,buildrundir,errorcheckandrundir,rundir,runindir,runoutput
      ;;
    run-shard)
      run_list "run (${SHARD}/${SHARDS})" -directive-mode coverage -directives run -shard-index "$((SHARD - 1))" -shard-total "$SHARDS"
      ;;
    windows-smoke)
      run_list "compile+errorcheck" -directive-mode coverage -directives compile,errorcheck
      run_list "root-run" -dirs . -directive-mode ci -directives run
      ;;
    all)
      run_list "coverage-all" -directive-mode coverage
      ;;
  esac
  exit 0
fi

if [[ -z "$LLGO_BIN" ]]; then
  echo "ci_compat_goroot.sh: --llgo <path> (or LLGO env var) is required" >&2
  exit 2
fi
if [[ ! -x "$LLGO_BIN" && ! -f "$LLGO_BIN" ]]; then
  echo "ci_compat_goroot.sh: llgo binary not found: $LLGO_BIN" >&2
  exit 2
fi

if [[ -z "$CACHE_DIR" ]]; then
  CACHE_DIR="$WORK_TMP/cache"
fi
mkdir -p "$CACHE_DIR"

to_native_path() {
  local p="$1"
  if [[ "$MODE" == "windows" ]] && command -v cygpath >/dev/null 2>&1; then
    cygpath -w "$p"
  else
    printf '%s' "$p"
  fi
}

LLGO_ABS="$(cd "$(dirname "$LLGO_BIN")" && pwd)/$(basename "$LLGO_BIN")"
CACHE_ABS="$(cd "$CACHE_DIR" && pwd)"
LLGO_NATIVE="$(to_native_path "$LLGO_ABS")"
CACHE_NATIVE="$(to_native_path "$CACHE_ABS")"

MERGED_XFAIL="$WORK_TMP/xfail-merged.yaml"
emit_merged_xfail_yaml "$WORK_TMP/overlay.yaml" > "$MERGED_XFAIL"
XFAIL_NATIVE="$(to_native_path "$MERGED_XFAIL")"

START_TS="$(date +%s)"
SUMMARY_ROWS=()

run_goroot_stage() {
  local label="$1"
  shift
  local t0 log status
  t0="$(date +%s)"
  log="$WORK_TMP/stage-${label//[^A-Za-z0-9._-]/-}.log"
  echo "==> [compat-goroot] Stage: ${label} (mode=${MODE})"
  status=0
  (
    cd "$REPO_ROOT/test"
    LLGO_CACHE="$CACHE_NATIVE" go test -v -count=1 -timeout 25m -run '^TestGoRootRunCases$' ./goroot -args \
      -goroot "$GOROOT_PATH" \
      -llgo "$LLGO_NATIVE" \
      -xfail "$XFAIL_NATIVE" \
      "$@"
  ) > "$log" 2>&1 || status=$?

  local elapsed pass xfail upass na skip ufail
  elapsed=$(( $(date +%s) - t0 ))
  pass="$(grep -c $'\tpass$' "$log" || true)"
  xfail="$(grep -c $'\texpected-fail$' "$log" || true)"
  upass="$(grep -c $'\tunexpected-pass$' "$log" || true)"
  na="$(grep -c $'\tnot-applicable$' "$log" || true)"
  skip="$(grep -c $'\thost-skip$' "$log" || true)"
  ufail="$(grep -c $'\tunexpected-fail$' "$log" || true)"

  echo "==> [compat-goroot] Stage ${label}: rc=${status} elapsed=${elapsed}s pass=${pass} xfail=${xfail} upass=${upass} na=${na} skip=${skip} ufail=${ufail}"
  SUMMARY_ROWS+=("| ${label} | ${pass} | ${xfail} | ${upass} | ${na} | ${ufail} | ${elapsed}s |")

  if [[ "$upass" -gt 0 ]]; then
    echo "==> [compat-goroot] Newly passing xfail cases in ${label}:"
    grep $'\tunexpected-pass$' "$log" | head -n 40 || true
  fi
  if [[ "$status" -ne 0 ]]; then
    echo "==> [compat-goroot] Stage ${label} FAILED; showing failing diagnostics:" >&2
    grep -E 'unexpected-fail|--- FAIL:|runner_test\.go:|FAIL\t' "$log" | tail -n 80 >&2 || tail -n 80 "$log" >&2
    return "$status"
  fi
  return 0
}

echo "==> [compat-goroot] mode=${MODE} profile=${PROFILE} shard=${SHARD}/${SHARDS} llgo=${LLGO_NATIVE}"

case "$PROFILE" in
  compile-errorcheck-nonrun)
    run_goroot_stage "compile+errorcheck" -directive-mode coverage -directives compile,errorcheck
    run_goroot_stage "nonrun" -directive-mode coverage -directives buildrun,buildrundir,errorcheckandrundir,rundir,runindir,runoutput
    ;;
  compile-errorcheck)
    run_goroot_stage "compile+errorcheck" -directive-mode coverage -directives compile,errorcheck
    ;;
  nonrun)
    run_goroot_stage "nonrun" -directive-mode coverage -directives buildrun,buildrundir,errorcheckandrundir,rundir,runindir,runoutput
    ;;
  run-shard)
    run_goroot_stage "run (${SHARD}/${SHARDS})" -directive-mode coverage -directives run \
      -shard-index "$((SHARD - 1))" -shard-total "$SHARDS"
    ;;
  windows-smoke)
    run_goroot_stage "compile+errorcheck" -directive-mode coverage -directives compile,errorcheck
    run_goroot_stage "root-run" -dirs . -directive-mode ci -directives run
    ;;
  all)
    run_goroot_stage "compile+errorcheck" -directive-mode coverage -directives compile,errorcheck
    run_goroot_stage "nonrun" -directive-mode coverage -directives buildrun,buildrundir,errorcheckandrundir,rundir,runindir,runoutput
    run_goroot_stage "run (1/1)" -directive-mode coverage -directives run
    ;;
esac

TOTAL_SEC=$(( $(date +%s) - START_TS ))
echo "==> [compat-goroot] Profile ${PROFILE} (${SHARD}/${SHARDS}) PASSED (${TOTAL_SEC}s total)"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "### LLGo GOROOT/test Summary (${MODE}, ${PROFILE} ${SHARD}/${SHARDS})"
    echo ""
    echo "| Stage | Pass | XFail | UPass | N/A | UFail | Wall Time |"
    echo "| --- | ---: | ---: | ---: | ---: | ---: | ---: |"
    if [[ "${#SUMMARY_ROWS[@]}" -gt 0 ]]; then
      for row in "${SUMMARY_ROWS[@]}"; do
        echo "$row"
      done
    fi
    echo "| **Total** | | | | | | **${TOTAL_SEC}s** |"
  } >> "$GITHUB_STEP_SUMMARY"
fi
