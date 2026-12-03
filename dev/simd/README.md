# Upstream archsimd compatibility gate

The native SIMD CI step runs `bash dev/test_upstream_archsimd.sh` with Go
1.27.0 and LLGo O2. It reads the instruction tests and their helpers from
`GOROOT/src/simd/archsimd/internal/simd_test`. On amd64 it also runs the
top-level `simd/archsimd` package tests from the same GOROOT.
`LLGO` selects the compiler. Set `LLGO_SIMD_ARTIFACT_DIR` to retain the
binaries, expected and actual case lists, and the top-level package logs
and per-test results used to compare the two compilers.
A removed or renamed selected case fails the list comparison instead of silently
reducing coverage. An amd64 host without AVX reports the upstream package's skip.

The AMD64 gate uses GOAMD64=v1 and the caller's effective CPU features.
Go 1.27.0 provides 184 AMD64 instruction tests. On an AVX2-only host some
20 cases skip and four mixed-feature cases can pass without exercising
their AVX512 assertions. On capable native hardware the same gate exercises
the enabled paths. Run the complete instruction
profile on Linux/amd64 with Intel SDE:

```sh
LLGO=/path/to/llgo SDE=/path/to/sde64 bash dev/test_simd_amd64_sde.sh
```

The native AMD64 gate also runs the seven tests in the top-level `simd/archsimd`
package. They exercise constant selection, grouped shuffles and ternary logic
through the package's test-only methods. Six must pass on AVX hosts.
`TestTern` must match the official Go result and skips when AVX512 is unavailable.

The Sapphire Rapids profile requires all 184 instruction tests and all seven
package tests to pass. It also exercises the portable 512-bit tests and the x86
instruction leaf tests. The ARM64 list contains 87 cases.
The compiler declaration tests
independently check the bodyless intrinsics for AMD64, ARM64 and Wasm.

The SDE runner preserves caller-supplied CPU overrides in `GODEBUG` and
requests `simd=512`. Its full-profile checks require all 184 instruction tests and
seven package tests to pass, and portable SIMD to select 512 bits. Overrides that remove a required
feature can therefore fail qualification. Set `SDE_TIMEOUT` to change the
per-binary test timeout (default `60m`).

The WASI gate runs the 73 upstream `archsimd` instruction tests with official Go
under Wasmtime and LLGo O2 under the pinned threaded Wasmer. It checks each
runner's list of passing tests against `dev/simd/upstream-archsimd-wasm.txt`.

To run locally, use Go 1.27.0 and put `wasmtime` on `PATH`. Install Wasmer with
`bash dev/install_wasmer.sh` and add the directory it prints to `PATH`. From the
repository root, run `LLGO=/path/to/llgo bash dev/test_upstream_simd_wasi.sh`.
