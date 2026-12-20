#!/usr/bin/env bash

set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

: "${LLGO:=llgo}"
# Preserve paths relative to the repository when entering the runtime module.
if [[ "$LLGO" == */* && "$LLGO" != /* ]]; then
  LLGO="$PWD/$LLGO"
fi
export GOEXPERIMENT=simd

# A portable vector's size depends on the selected variant. Both compilers
# must reject the upstream fixture that uses its size as an array length.
fixture="$(go env GOROOT)/src/simd/testdata/errors_test.go"
for compiler in go "$LLGO"; do
  if diagnostic=$("$compiler" test -run '^$' "$fixture" 2>&1); then
    echo "$compiler accepted $fixture" >&2
    exit 1
  fi
  if [[ "$diagnostic" != *'array length unsafe.Sizeof(v_from_simd) (value of type uintptr) must be constant'* ]]; then
    echo "$diagnostic" >&2
    exit 1
  fi
done

# The runtime is a separate module. Exercise the software FMA implementation
# against the host Go and high-precision references through LLGo as well.
(cd runtime && "$LLGO" test -O2 -count=1 -timeout=2m ./internal/runtime/math)

# Keep the generated upstream instruction corpus in GOROOT, with explicit
# per-architecture lists of the cases qualified for LLGo.
LLGO="$LLGO" bash dev/test_upstream_archsimd.sh

arch=$(go env GOARCH)
if [[ "$arch" != amd64 ]]; then
  "$LLGO" test -O0 -count=1 -timeout=2m ./test/simd/... ./test/std/simd
  "$LLGO" test -O2 -count=1 -timeout=2m ./test/simd/... ./test/std/simd
  GODEBUG=simd=0 "$LLGO" test -O2 -count=1 -timeout=2m ./test/simd/portable ./test/std/simd
  if [[ "$arch" == arm64 ]]; then
    GODEBUG=cpu.pmull=off "$LLGO" test -O2 -count=1 -timeout=2m \
      -run '^(TestSIMDGuardedPMULL|TestPortableSelection|TestPortableBridgeCarryless)$' ./test/simd ./test/simd/portable
  fi
  exit
fi

export GOAMD64=v1
if [[ -n "${LLGO_SIMD_ARTIFACT_DIR:-}" ]]; then
  output=$LLGO_SIMD_ARTIFACT_DIR
  mkdir -p "$output"
else
  output=$(mktemp -d)
  trap 'rm -rf "$output"' EXIT
fi

for profile in O0-off O2-off O2-thin O2-full; do
  opt=${profile%%-*}
  lto=${profile#*-}
  flags=("-$opt")
  if [[ "$lto" != off ]]; then
    flags+=("-lto=$lto")
  fi
  echo "SIMD: amd64 $profile"
  for suite in arch portable; do
    package=./test/simd
    filter='^TestSIMD(FMV|X86|Bridge|Extend|Narrow|Resize|Horizontal|Interleave|ConversionResize|PairShuffle|ScalarPermute|ConcatShift|ClearAVX|512|256)'
    settings=(cpu.avx2=off cpu.avx=off cpu.fma=off cpu.all=off)
    if [[ "$suite" == portable ]]; then
      package+=/portable
      filter='^TestPortable'
      settings+=(simd=0 simd=128 simd=+128)
      # Use +128 when independently disabling AVX: AVX2 may remain
      # enabled while Go's all-feature width falls below 128.
      for width in 0 +128; do
        for feature in avx2 avx fma all; do
          settings+=("simd=$width,cpu.$feature=off")
        done
      done
    fi
    binary="$output/simd-$suite-$profile.exe"
    "$LLGO" test "${flags[@]}" -c -o "$binary" "$package"
    "$binary" -test.v -test.count=1 -test.timeout=2m
    if [[ "$suite" == arch ]]; then
      selection=$("$binary" -test.v -test.run='^TestSIMD(FMVOutlineCallers|512FixedRegisterCall|512AESRound)$')
      if [[ "$selection" == *"--- PASS: TestSIMDFMVOutlineCallers ("* ]]; then
        GODEBUG=cpu.all=off LLGO_TEST_MASKED_YMM=1 "$binary" -test.v -test.run='^TestSIMD(FMVOutlineCallers|256FixedRegisterIndirect)$'
      fi
      if [[ "$selection" == *"--- PASS: TestSIMD512AESRound ("* ]]; then
        GODEBUG=cpu.all=off LLGO_TEST_MASKED_AES=1 "$binary" -test.v -test.run='^TestSIMD512AESRound$'
      fi
      if [[ "$selection" == *"--- PASS: TestSIMD512FixedRegisterCall/taken"* ]]; then
        GODEBUG=cpu.all=off LLGO_TEST_MASKED_ZMM=1 "$binary" -test.v -test.run='^TestSIMD512FixedRegisterCall$'
      fi
    else
      upstream_binary="$output/simd-std-$profile.exe"
      "$LLGO" test "${flags[@]}" -c -o "$upstream_binary" ./test/std/simd
      "$upstream_binary" -test.v -test.count=1 -test.timeout=2m
      selection=$("$binary" -test.v -test.run='^TestPortableFMVSelection$')
      if [[ "$selection" == *"AVX2=true"* ]]; then
        # The forced width bypasses Go's VPCLMULQDQ eligibility reduction;
        # LLGo still lowers carryless multiplication safely at the baseline.
        settings+=(simd=+256 simd=+256,cpu.fma=off simd=+256,cpu.vpclmulqdq=off)
        rejected_settings=()
        if [[ "$selection" == *"AVX512=true"* ]]; then
          settings+=(simd=+512 simd=+512,cpu.vpclmulqdq=off)
        else
          rejected_settings+=(simd=+512 simd=256,cpu.avx2=off simd=+256,cpu.avx2=off)
        fi
        if [[ "$selection" == *"width=512 emulated=false"* ]]; then
          settings+=(simd=256 simd=512)
        elif [[ "$selection" == *"width=256 emulated=false"* ]]; then
          settings+=(simd=256)
          rejected_settings+=(simd=512)
        else
          rejected_settings+=(simd=256 simd=512)
        fi
        for debug in "${rejected_settings[@]}"; do
          echo "SIMD portable: $profile rejects GODEBUG=$debug"
          rejection="$output/rejected-width.log"
          if GODEBUG="$debug" "$binary" -test.run='^TestPortableRequestedWidth$' >"$rejection" 2>&1; then
            echo "unsupported width was accepted: $debug" >&2
            exit 1
          fi
          if ! grep -q 'is larger than the simd length' "$rejection"; then
            cat "$rejection" >&2
            exit 1
          fi
        done
      fi
    fi
    for debug in "${settings[@]}"; do
      echo "SIMD $suite: $profile GODEBUG=$debug"
      GODEBUG="$debug" "$binary" -test.v -test.count=1 -test.timeout=2m -test.run="$filter"
      if [[ "$suite" == portable ]]; then
        GODEBUG="$debug" "$upstream_binary" -test.v -test.count=1 -test.timeout=2m
      fi
    done
  done
done
