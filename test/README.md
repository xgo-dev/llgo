# LLGo Test Suites

The `test/` module (`github.com/xgo-dev/llgo/test`) organizes execution,
compatibility, and black-box CLI suites by feature domain. Compiler-internal
unit, pipeline, and formal verification suites live alongside the compiler in
the root module.

## Root Module Compiler Test Suites

- `internal/arch_test.go`, `internal/repo_inventory_test.go`: one-way layered
  import DAG enforcement, Windows-safe filename checks, and repository test
  suite inventory ratchet.
- `internal/dag/`: DAG build driver, multi-level disk/memory cache, CGU
  sharding, scheduler, codegen memory/trimpath, `stat_index`, entry LIR, and
  DAG cache-key formal models.
- `internal/irgate/`: whole-pipeline LLVM IR, assembly, golden IR snapshots
  (`internal/irgate/testdata/ir_snapshots/`), auto-vectorization, sanitizer IR,
  DCE/pruning, and optimization regression gates.
- `internal/audit/`: cross-layer compiler/runtime formal audits (`nounwind`
  call-graph reachability and synthetic symbol consistency).

## `test/` Directory Layout

- `test/` (root): builtin `print`/`println` formatting probe (`print_builtin_*`).
- `test/std/`: Go standard library compatibility suites (`llgo test ./std/...`).
- `test/go/`: Go language, runtime, and compiler semantics suites grouped by
  feature domain:
  - `test/go/syntax/`: comprehensive Go syntax, builtins, generics, iterators,
    async coloring, and LLGo directive 5-form checks.
  - `test/go/semantics/`: RTTI, JSON v2, SwissMap, FMA suppression, type unions,
    uncomparable interface equality, promoted foreign methods, and live GODEBUG.
  - `test/go/concurrency/`: channels, `sync.Cond`, `select`, and timers.
  - `test/go/syncpool/`: `sync.Pool` concurrency and thread-isolation tests.
  - `test/go/escape/`: escape analysis and zero-allocation ceiling suites
    (`escape/allocs`, `escape/noescape_alloc`).
  - `test/go/closure/`: closure, method value/expression, and `funcPC` tests.
  - `test/go/coro/`: stackless coroutine frames, compressed mutex, and deep
    recover semantics.
  - `test/go/defersemantics/`: defer ordering, loop defers, range-func defers,
    and multi-local exception landingpad tests.
  - `test/go/faultrecover/`: `debug.SetPanicOnFault`, finalizer sret, and
    direct defer recover depth tests.
  - `test/go/multicore/`: solo multi-core CPU scaling, scheduler/netpoll/STW
    stress, mcache scavenging, and GMP syscall handoff suites.
  - `test/go/preempt/`: cooperative loop preemption and strip-mining tests.
  - `test/go/reflectabi/`, `test/go/reflectmethod/`: `reflect.MakeFunc`,
    `reflectcall` ABI, and method dispatch tests.
  - `test/go/runtimeabi/`, `test/go/runtimehooks/`: finalizers/cleanups,
    inline tracebacks, `GOMEMLIMIT`, fork/signal/SIGPIPE, and write barriers.
  - `test/go/linkname/`, `test/go/memprofile/`, `test/go/receivernil/`,
    `test/go/typeparamembed/`: targeted linkname, MemProfile, nil-receiver
    evaluation, and generic embedding suites.
- `test/simd/`: all Go 1.27 SIMD execution suites (`./simd`, `./simd/archsimd`,
  `./simd/portable`), run with `GOEXPERIMENT=simd` alongside `./std/simd`.
- `test/cgo/`: native CGo / C11 interop tests (`./cgo/c11`, C ABI, exports).
- `test/e2e/`: strictly black-box `llgo` CLI, build-mode (`c-archive`,
  `c-shared`, `plugin`), DWARF/PCLNTab/DCE artifact inspection, sanitizer,
  cross-target, QEMU bare-metal, and Wasm matrix tests.
- `test/goroot/`: upstream `GOROOT/test` conformance runner (`xfail.yaml`,
  `notapplicable.yaml`).
- `test/cmd/llgo/`: `llgo` and `llgo tool compile` CLI compatibility tests.
- `test/coverageprobe/`, `test/installer/`, `test/sizebuild/`, `test/wasm/`,
  `test/windows/`: coverage, installer scripts, binary-size harness, Wasm
  oracles, and Windows-specific suites.

## Running Suites Locally

```sh
# Build the compiler binary
go build -trimpath -buildvcs=false -o /tmp/llgo ./cmd/llgo

# Fast cross-platform curated gate (tool compile, goroot smoke, std/go, multicore, e2e)
bash ./chore/ci_curated_gate.sh --llgo /tmp/llgo

# Sharded std + go compatibility suite
bash ./chore/ci_compat_std.sh --llgo /tmp/llgo --shard 1 --shards 1 --with-multicore --with-demos

# Active extra suites (cmd/llgo, cgo/c11, e2e, installer, sizebuild, wasm, simd, root)
bash ./chore/ci_compat_extras.sh --llgo /tmp/llgo
```

## Go Toolchain Version Matrix

CI builds the compiler and repository tooling with the Go release pinned in
`.go-version`. Representative multi-version checks can be run locally via
`dev/test_go_version.sh` (or `dev/test_go_versions.sh`), and Wasm runtime lanes
via `dev/test_wasm_runtime_go_version.sh`.
