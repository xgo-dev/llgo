#!/usr/bin/env bash

# Run the qualified upstream instruction tests without copying generated tests
# or their internal helpers out of GOROOT. See dev/simd/README.md.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
: "${LLGO:=llgo}"
export GOEXPERIMENT=simd
arch=$(go env GOARCH)
case "$arch" in
  amd64)
    export GOAMD64=v1
    ;;
  arm64) ;;
  *) echo "Upstream archsimd: no qualified profile for $arch"; exit 0 ;;
esac

if [[ -n "${LLGO_SIMD_ARTIFACT_DIR:-}" ]]; then
  output=$LLGO_SIMD_ARTIFACT_DIR
  mkdir -p "$output"
else
  output=$(mktemp -d)
  trap 'rm -rf "$output"' EXIT
fi

expected="$output/upstream-archsimd-$arch-expected.txt"
: > "$expected"
filter='^('
separator=''
while IFS= read -r name; do
  # Git may check out the case lists with CRLF on Windows.
  name=${name%$'\r'}
  case "$name" in ''|'#'*) continue ;; esac
  [[ "$name" =~ ^Test[A-Za-z0-9_]+$ ]] || { echo "Invalid upstream case: $name" >&2; exit 1; }
  printf '%s\n' "$name" >> "$expected"
  filter+="$separator$name"
  separator='|'
done < "dev/simd/upstream-archsimd-$arch.txt"
[[ -s "$expected" ]] || { echo "Empty upstream case list" >&2; exit 1; }
filter+=')$'
package=simd/archsimd/internal/simd_test

echo "Upstream archsimd: $arch official Go reference"
go test -v -count=1 -timeout=5m -run="$filter" "$package"
binary="$output/upstream-archsimd-$arch.exe"
"$LLGO" test -O2 -c -o "$binary" "$package"
actual="$output/upstream-archsimd-$arch-actual.txt"
# testing writes names to stdout; runtime diagnostics on stderr must remain
# visible in the CI log without becoming entries in the case list.
list_status=0
"$binary" -test.list="$filter" > "$actual.raw" 2> "$actual.stderr.raw" || list_status=$?
cat "$actual.stderr.raw" >&2
[[ "$list_status" == 0 ]] || exit "$list_status"
# Native Windows executables may also emit CRLF. Normalize only the line ending
# before checking the exact set of test names; retain the raw output for diagnosis.
sed $'s/\r$//' "$actual.raw" > "$actual"
sed $'s/\r$//' "$actual.stderr.raw" > "$actual.stderr"
# Upstream TestMain exits before listing any tests on amd64 without AVX.
if [[ -s "$actual" ]] || ! grep -Fxq 'Skipping tests: AVX is not available' "$actual.stderr"; then
  # A renamed/removed upstream case must not turn the gate into a silent no-op.
  sort "$expected" > "$expected.sorted"
  sort "$actual" > "$actual.sorted"
  diff -u "$expected.sorted" "$actual.sorted"
  echo "Upstream archsimd: $arch LLGo O2"
  "$binary" -test.v -test.count=1 -test.timeout=5m -test.run="$filter"
fi

if [[ "$arch" == amd64 ]]; then
  # The package's own tests use methods exposed by export_test.go.
  package=simd/archsimd
  prefix="$output/upstream-archsimd-package-amd64"
  echo "Upstream $package: amd64 official Go reference"
  go test -v -count=1 -timeout=5m "$package" 2>&1 | tee "$prefix-go.log"
  echo "Upstream $package: amd64 LLGo O2"
  "$LLGO" test -O2 -c -o "$prefix.exe" "$package"
  "$prefix.exe" -test.v -test.count=1 -test.timeout=5m 2>&1 | tee "$prefix-llgo.log"

  # Even when TestMain skips the package, exercise the augmented-package link.
  if grep -Fq 'Skipping tests: AVX is not available' "$prefix-go.log"; then
    grep -Fq 'Skipping tests: AVX is not available' "$prefix-llgo.log"
    exit 0
  fi

  # Six cases must pass on AVX hosts. TestTern follows Go's AVX512 query.
  tern=PASS:
  if grep -q '^--- SKIP: TestTern ' "$prefix-go.log"; then tern=SKIP:; fi
  awk -v tern="$tern" '/^Test/ {sub(/\r$/, ""); print $1, ($1 == "TestTern" ? tern : "PASS:")}' \
    dev/simd/upstream-archsimd-package-amd64.txt | sort > "$prefix-expected"
  for compiler in go llgo; do
    awk '/^--- (PASS|SKIP): Test/ {print $3, $2}' "$prefix-$compiler.log" | sort > "$prefix-$compiler.results"
    diff -u "$prefix-expected" "$prefix-$compiler.results"
  done
fi
