#!/usr/bin/env bash
# Run on a Linux/amd64 LLGo build host with Intel SDE available.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
: "${SDE:=sde64}" "${LLGO:=llgo}"
export GOEXPERIMENT=simd GOAMD64=v1
output=$(mktemp -d)
trap 'rm -rf "$output"' EXIT
for compiler in go "$LLGO"; do
  build=("$compiler" test)
  if [[ "$compiler" != go ]]; then build+=(-O2); fi
  for package in ./test/simd ./test/simd/portable ./test/std/simd simd/archsimd/internal/simd_test simd/archsimd; do
    "${build[@]}" -c -o "$output/test" "$package"
    filter=.
    if [[ "$package" == ./test/simd ]]; then filter='^TestSIMD(512|X86)'; fi
    GODEBUG="${GODEBUG:+$GODEBUG,}simd=512" "$SDE" -spr -- "$output/test" -test.count=1 -test.timeout="${SDE_TIMEOUT:-60m}" -test.v -test.run="$filter" >"$output/result" || { cat "$output/result"; exit 1; }
    cat "$output/result"
    if [[ "$package" == ./test/simd ]]; then
      grep -q 'AVX512=true VPCLMULQDQ=true' "$output/result"
      GODEBUG="${GODEBUG:+$GODEBUG,}cpu.pclmulqdq=off" "$SDE" -spr -- "$output/test" -test.count=1 -test.run='^TestSIMD(X86Guarded|512Mixed)CarrylessMultiply$' -test.v | tee "$output/result"
      grep -q 'AVX512=true VPCLMULQDQ=true FMA=true' "$output/result"
      GODEBUG="${GODEBUG:+$GODEBUG,}cpu.vpclmulqdq=off" "$SDE" -spr -- "$output/test" -test.count=1 -test.run='^TestSIMD(X86Guarded|512Mixed)CarrylessMultiply$' -test.v | tee "$output/result"
      grep -q 'AVX512=true VPCLMULQDQ=false FMA=true' "$output/result"
      GODEBUG="${GODEBUG:+$GODEBUG,}cpu.fma=off" "$SDE" -spr -- "$output/test" -test.count=1 -test.run='^TestSIMD(512MixedCarrylessMultiply|X86GuardedAlternatingFMA)$' -test.v | tee "$output/result"
      grep -q 'AVX512=true VPCLMULQDQ=true FMA=false' "$output/result"
      # Sapphire Rapids supports the register transfers and AES with Go queries off.
      # The disabled AVX and AVX512 guards leave the round and conversion outputs untouched.
      GODEBUG=cpu.all=off LLGO_TEST_MASKED_YMM=1 LLGO_TEST_MASKED_ZMM=1 LLGO_TEST_MASKED_AES=1 "$SDE" -spr -- "$output/test" -test.count=1 \
        -test.run='^TestSIMD(FMVOutlineCallers|256FixedRegisterIndirect|512FixedRegisterCall|512AESRound|X86GuardedRoundAndConvert)$' -test.v
      GODEBUG="${GODEBUG:+$GODEBUG,}cpu.avx512f=off,cpu.sha=off" "$SDE" -spr -- "$output/test" -test.count=1 -test.run='^TestSIMD(512((VBMI2|EitherGuard|IndependentGuards)WideCall|MixedCarrylessMultiply)|X86Guarded(CarrylessMultiply|RotateAndLeadingZeros|Permute|RoundAndConvert))$' -test.v | tee "$output/result"
      grep -q '^[[:space:]]*--- PASS: TestSIMDX86GuardedCarrylessMultiply/512 ' "$output/result"
      grep -q 'AVX512=false VPCLMULQDQ=true$' "$output/result"
      grep -q 'AVX512=false VPCLMULQDQ=true FMA=true' "$output/result"
      grep -q 'AVX2=true AVX512=false VBMI2=true' "$output/result"
      grep -q 'FMA=true SHA=false AVXVNNI=true VBMI2=true' "$output/result"
      # Go 1.27 has no GODEBUG switches for VBMI or VBMI2. Skylake Server
      # supplies the AVX512 width while excluding both optional instructions.
      "$SDE" -skx -- "$output/test" -test.count=1 -test.run='^TestSIMDX86(Guarded(Funnel|Permute)|NarrowCompress)$' -test.v | tee "$output/result"
      grep -q 'AVX2=true AVX512=true VBMI=false' "$output/result"
      grep -q 'VBMI2=false' "$output/result"
    elif [[ "$package" == ./test/simd/portable ]]; then
      grep -q 'width=512 emulated=false AVX512=true' "$output/result"
    elif [[ "$package" == simd/archsimd* ]]; then
      manifest=dev/simd/upstream-archsimd-amd64.txt
      if [[ "$package" == simd/archsimd ]]; then manifest=dev/simd/upstream-archsimd-package-amd64.txt; fi
      awk '/^--- PASS: Test/ {print $3}' "$output/result" | sort >"$output/passed"
      awk '/^Test/ {print $1}' "$manifest" | sort >"$output/expected"
      diff -u "$output/expected" "$output/passed"
    fi
  done
done

# Exercise Clang's textual IR path with a v3 callee and an AVX512 caller.
GOAMD64=v3 "$LLGO" test -O2 -gen-llfiles -lto=thin -c -o "$output/test" ./test/simd
"$SDE" -spr -- "$output/test" -test.count=1 -test.run='^TestSIMD256CrossPackageAVX512$' -test.v | tee "$output/result"
grep -q '^--- PASS: TestSIMD256CrossPackageAVX512' "$output/result"
