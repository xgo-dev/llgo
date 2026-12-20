# LLVM instrumentation PGO with ThinLTO and Full LTO

LLGo supports instrumentation-based profile-guided optimization for native Linux/amd64 and macOS/arm64 executables. `-llvmpgo` works with `build`, `run`, `test`, `install`, `debug` and `cmptest`, independently of the LTO selection and LLGo's CPU-profile-guided inlining.

## Train and rebuild

```sh
mkdir -p profiles
llgo build -O2 -lto=thin -llvmpgo=generate -o app.train ./cmd/app
LLVM_PROFILE_FILE="$PWD/profiles/app-%m-%p.profraw" ./app.train
llvm-profdata merge -o profiles/app.profdata profiles/*.profraw
llgo build -O2 -lto=thin -llvmpgo=profiles/app.profdata -o app ./cmd/app
```

Set the C and C++ drivers to Clang from the same LLVM major version as LLGo. Training also requires a matching Clang link driver and its native compiler-rt profile runtime.

Run the training executable with a representative workload. `%m` and `%p` distinguish binaries and processes. Merge the resulting raw files with `llvm-profdata` from the same LLVM toolchain as LLGo. Repeat both builds with `-lto=full` to select Full LTO, or omit `-lto` in both for native object generation. `-llvmpgo=off` is the default and can override a setting in `GOFLAGS`.

`llgo test -llvmpgo=generate ./...` can collect profiles from several test binaries. With `LLVM_PROFILE_FILE` unset it prints a per-process output pattern in the invocation directory. A relative input to `-llvmpgo` resolves against the invocation directory, including after `-C`. One explicit profile applies to all selected packages. LLVM instrumentation uses indexed `.profdata` files. [Clang instrumentation profiles](https://clang.llvm.org/docs/UsersManual.html#profiling-with-instrumentation)

To combine a CPU profile with LLVM PGO, pass `-pgo=cpu.pprof` to **both** builds in the example. LLGo uses the CPU samples to guide hot-function inlining. The LLVM profile records execution counts for the control flow produced with those inlining decisions. Each profile has its own cache fingerprint. [LLGo inlining policy](../Inlining.md)

## Package optimization and linking

`internal/build.optimizeLLVMModule` runs after ABI lowering and target specialization. It uses `Module.RunPassesWithPGO` from the XGo LLVM Go binding to select the LLVM 23 package pipeline with per-call instrumentation options. For `-Os` and `-Oz`, LLGo selects the O2 pipeline with the appropriate size attributes, as it does in ordinary builds.

| LTO selection | Package pipeline | Link input |
| --- | --- | --- |
| Omitted | `default<O…>` | Native object |
| `-lto=thin` | `thinlto-pre-link<O…>` | Bitcode with a ThinLTO summary |
| `-lto=full` | `lto-pre-link<O…>` | Full LTO bitcode |

`IRInstr` inserts counters and enables atomic updates for concurrent goroutines. The training link uses Clang to select the target compiler-rt profile runtime, including when LLGo relinks to finalize PCLN metadata. `IRUse` attaches counts to the corresponding control flow in the same package pipeline. LTO then consumes those annotations while importing, inlining and generating code. The optional LLGo Full LTO plugin can run with either build. [LLVM's pre-link instrumentation pipeline](https://github.com/llvm/llvm-project/blob/llvmorg-23.1.6/llvm/lib/Passes/PassBuilderPipelines.cpp)

Keep the toolchain, build tags, optimization level and LTO mode aligned between training and release. In particular, LLGo can import cross-package inline bodies before profiling in ordinary and ThinLTO builds. Full LTO leaves that work to the linker. The same source can therefore attribute a call to a different function even when its CFG hash still matches.

Two packages can emit the same generic function with different control-flow graphs after pre-inlining. On Mach-O and ELF the training pipeline keeps each variant's weak profile data and counters local when LLVM has no deduplicating COMDAT group. The runtime can then merge matching names and CFG hashes without counting an execution twice. On ELF a linker can discard an entirely unused variant. LLVM may report a stale CFG with zero counts discarded when another variant has the same name.

## Inputs and diagnostics

LLGo snapshots the input once per build invocation. The optimizer and Clang read that snapshot. Package archive fingerprints include the PGO action and the SHA-256 digest of the use profile. Replacing a profile in place triggers recompilation. Moving identical bytes preserves cache reuse. Pure Go frontend type and SSA data can be shared across these backend builds. For cgo, a change to the Clang profile mode can change the Go type generated from a conditional C declaration and invalidates the affected frontend entries.

LLVM applies the records that match after a source change. LLGo validates the indexed input before building packages and reports when a linked program has zero Go function matches, including on warm-cache builds. C and C++ source compiled by LLGo with the matching Clang toolchain can contribute to the same profile. Generated cgo preambles have a stable logical source identity so their static functions can match across builds. Assembly and precompiled libraries retain their existing code.

The first implementation covers hosted executables. Windows needs an exit path that reliably flushes counters when calling `ExitProcess`. C archives and shared libraries need a contract for the final host link and profile ownership. Wasm and bare metal need a way to export raw counters.

## Regression coverage

`TestLLVMProfileRoundTrip` trains four Go goroutines that call into an imported package. Two workloads invert the hot branch and exercise normal return and nonzero `os.Exit`. The test checks raw counts, indexed profile consumption and executable behavior for the native, ThinLTO and Full LTO pipelines. The LTO cases also load a pprof CPU profile. The ThinLTO case checks archive reuse after moving the LLVM profile and invalidation after disabling CPU PGO. The binding tests check atomic increments and the direction of the annotated branch weights. Run the focused integration test with the repository's native LLVM toolchain.

```sh
go test ./internal/build -run '^TestLLVMProfileRoundTrip$' -count=1
```
