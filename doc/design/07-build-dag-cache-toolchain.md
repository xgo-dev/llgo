# Proposal 07: Toolchain Discovery, Streaming Build/Test DAG, 4-Layer Cache, CGU Sharding & Full CLI Parity

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: Orchestrates Proposals `01`–`06`  
> **Packages**: [toolchain/toolchain.go](../../toolchain/toolchain.go) (public L1), [packages/packages.go](../../packages/packages.go) (public L2), [build/build.go](../../build/build.go) (public L3), [internal/dag/cache.go](../../internal/dag/cache.go), `cmd/llgo`, `cmd/chore`

---

## 1. Goals

Deliver **faster-than-`go` cold and warm builds** on large Go repositories while keeping compiler peak RSS strictly bounded, providing drop-in Go CLI compatibility, supporting seamless cross-compilation toolchains, and maximizing parallelism across `llgo build` and `llgo test ./...`.

---

## 2. First-Class Public `toolchain` & Zero-LLVM `build` Decoupling

### 2.1 Split Lazy Toolchain Discovery (`toolchain/`)
[toolchain/toolchain.go](../../toolchain/toolchain.go) deliberately splits discovery into **two independent entry points** so frontend/IDE consumers (`packages`, `types`, `gopls`/LSP, `llcppg`) **never probe or download LLVM/Clang/SDK binaries**:
- **`toolchain.ResolveGo(GoOptions) (*GoToolchain, error)`**: Pure-Go `GOROOT` / `GOTOOLCHAIN` discovery (zero LLVM probing):
  1. Explicit `GoOptions.GOROOT` / `GOROOT` env;
  2. `go.mod` `toolchain go1.X.Y` / `go 1.X` directives combined with `GOTOOLCHAIN` (`local` | `auto` | explicit version);
  3. Local Go module cache (`$GOMODCACHE/golang.org/toolchain@v0.0.1-go...`) or standard system install paths;
  4. When `GOTOOLCHAIN=auto` and no local matching GOROOT exists, downloads the official Go toolchain archive with SHA-256 verification and cross-process file locking into the local cache.
  - Locates `pkg/tool/<os>_<arch>/cgo` strictly on demand (only when a package contains non-flag-only `import "C"`).
- **`toolchain.ResolveNative(NativeOptions) (*NativeToolchain, error)`**: Invoked ONLY by Stage 7 / `build` / `internal/dag`:
  - **LLVM / Clang / LLD**: Unified resolution priority `LLGO_LLVM_CONFIG` → `LLVM_CONFIG` → bundled LLGo LLVM prefix → system `PATH` / Homebrew / `/usr/lib/llvm-*`. Records exact binary path, LLVM version, and binary content hash into `NativeToolchain.Fingerprint()`.
  - **Platform SDKs & Sysroots**: macOS zero-subprocess `os.Stat` fast path for CLT SDK (`/Library/Developer/CommandLineTools/SDKs/MacOSX.sdk`) with cached fallback to `xcrun --show-sdk-path`; Linux native/cross glibc & musl sysroots; Windows MSVC / Windows SDK / MinGW-w64.
  - **Wasm & Embedded Toolchains**: Checksum-verified, file-locked auto-fetch for `wasi-sdk`, `emscripten`, `esp-clang` (Xtensa), ARM/RISC-V bare-metal toolchains, and QEMU emulators.

### 2.2 How `build.Session` Invokes LLVM with Zero LLVM Transitive Dependencies
Public [build/build.go](../../build/build.go) never imports LLVM or CGo packages (enforced by [internal/arch_test.go](../../internal/arch_test.go)). Execution is explicitly wired through `build.Config.Driver`:
1. **In-Process LLVM Driver**: `cmd/llgo` (or an embedder choosing to link LLVM in-process) explicitly passes a concrete `build.Driver` backed by `internal/dag` + `internal/backend/llvm`.
2. **Pure-Go Out-of-Process Fallback (`build.ExecDriver(llgoBin)`)**: External pure-Go consumers (`xgo`, CI tools, IDEs on machines without LLVM C headers) construct a zero-CGo driver delegating builds/tests to an installed `llgo` binary.
3. **Explicit Error (`build.ErrNoDriver`)**: Calling `Session.Build`/`Test` with `Driver == nil` fails explicitly rather than relying on hidden `init()` side effects.

---

## 3. Four-Layer Content-Addressed Cache with Early Cutoff

Cache keys use `CompilerHash + Toolchain.Fingerprint + Target/Opt/Coro/GC/GCRoot/LTO/Sanitizer Config + InputHashes` (including sibling C/C++/ObjC `.h` headers and `//go:embed` blobs) at the layers that consume them. Package-local `-ldflags -X` overrides enter only L3 (`dag.StringOverridesConfig`, Phase 0 CLI/Stage 6.1 wiring pending) and never L1/L2 or `ipa.PlanKey`. Backend ID and emitter fingerprint enter L3; a backend-only change can reuse frontend summaries.

| Cache Layer | Artifact Stored | Invalidation & Early-Cutoff Behavior |
|---|---|---|
| **L1: Frontend Export Cache** | `ExportData` (`go/types` + LLGo metadata: `CallConv`, `HostLayout`, `LinkSpecs`, `NoEscape`, `NoCallback`) | Keyed by package source/header/embed hashes + upstream L1 `ExportData` hashes. Editing a function body without changing its signature hits L1 for all downstream packages (skips re-parsing & re-typechecking upstream). |
| **L2: Canonical GoIR & Summary Cache *(Early Cutoff)*** | Frozen `Canonical goir` + local `L2 RawSummary` + semantic `RawSummary.Digest()` *(program-independent, shared across all entries/tests)*; entry-specific `ProgramFacts` live in the separate IPA plan cache keyed by `ipa.PlanKey` | **Stops rebuild cascades**: When a package body changes without altering its `RawSummary.Digest()` (exported `MaySuspend`, `MaySafepoint`, escape summary, RTA types, init summaries, and inline candidate digests), the IPA plan cache hits and **all downstream packages hit Stage 4–7 cache directly**. |
| **L3: CGU Object Cache** | Deterministic SSA-sharded `.o` / `.bc` + per-CGU `.pcln.o` keyed by `dag.ObjectKey(backend, cguHash, pkgSliceHash, config)` (or `dag.StartupConfig` for entry startup CGUs) | Large packages split at Stage 7 into deterministic Codegen Units (CGUs). Editing 1 function inside a 500-function package recompiles **only 1 CGU whenever the package's `SliceHash` (consumed whole-program assumptions) is unchanged**; if a package-level assumption changes in Phase 0, all shards of that package receive the new `SliceHash` and invalidate cleanly (Phase 1 refines `ComputeSliceHash` to filter by each CGU's consumed external-symbol closure so unrelated shards stay cached). The converged 2-symbol coroutine ABI (`pkg.F` + package-private `pkg.F$resume`, Proposal `03`) halves coroutine function/symbol counts relative to 4-symbol lowering; because post-suspend code appears in both functions when split, Phase 0 A/B gates below track stripped binary size and LLVM stage time explicitly. |
| **L4: Shared Base & Link Cache** | Precompiled `runtime` sharded `.a`, shared GOROOT stdlib cache (`LLGO_SHARED_STD_CACHE`), CGo `.o`, static `.a` cfence metadata `.o`, ThinLTO disk cache | Shared across all projects on the machine (bucketed by `Target+Coro+GC+GCRoot+Opt+GoMinor`), cutting fresh-project cold builds to near-warm speed. |

### Plan reuse and link reuse

Stage 1.5 applies the [entry rewrite](01-frontend-directives-cgo.md#8-stage-15-entry-specialization) before the DAG schedules dependency bodies. The L2 index stores each raw summary's semantic digest alongside the canonical artifact digest. `ipa.PlanKey` reads just the entry digest, dependency digests indexed by resolved package ID, entry variant, requested safe-stdlib set, and compiler/target/analysis configuration salt. If the key matches a complete cached plan, reuse that plan's frozen facts without decoding the dependency summaries or rerunning `ipa.Analyze`. On a miss, analyze the summaries and publish the complete plan atomically. A non-inline body edit can change local object code while preserving the plan. A changed candidate body digest participates in plan lookup and in every consuming caller's slice.

L3 uses `dag.ObjectKey` with canonical CGU content, the package's `SliceHash`, codegen salt (target, toolchain, flags, package-local `-ldflags -X` overrides via `dag.StringOverridesConfig`, and artifact kind), and backend ID/fingerprint. Because `-ldflags -X` is applied in Stage 6.1 `staticdata` (never Stage 2), consecutive `A → B → A` warm builds with `-X dep.Version=A` vs. `=B` share 100% of L2 `Canonical goir`, `PlanKey`, and unrelated packages' L3 objects — recompiling only `dep` on `A → B` and hitting all layers (0 recompiles, 0 relinks) on `B → A`. Under shared-stdlib caching (`IsSharedStdPkg` / `KeepAllSafeStd`), Stage 4–6 and `ComputeSliceHash` consume the exact same conservative entry-independent fact set (`IfaceSlotForPkg`, `FactoryMethodForPkg`, `NeedsAllMethodTablesForPkg`), so shared stdlib packages reuse one L3 `.o` across entries whenever all consumed direct-callee call facts and other codegen inputs (such as `HasCCallback` and build configuration) match (the normal case when the full safe-stdlib dependency closure is listed in `KeepAllSafeStd`) and invalidate cleanly if a non-shared direct callee's resolved `FuncFacts` or whole-program codegen flags change, matching clean rebuilds bit-for-bit. Ordinary package slices cover resolved initializer pruning, safe-stdlib retention, the effective method-table requirement and IPO facts (including `ReadOnlyParamMask` and `RetSlotParamMasks`). For the CGU that emits entry startup, use `dag.StartupConfig(config, caps.RuntimeInitFlags)` at every cache lookup that can skip startup emission (composing `dag.StartupConfig(dag.StringOverridesConfig(config, overrides), caps.RuntimeInitFlags)` if the same CGU also defines package-local `-X` string globals). All other CGUs use their ordinary codegen configuration, so test entries with different runtime argument requirements can still share dependency objects. Under simultaneous cold starts (such as `llgo test ./...`), `dag.ObjectFlight` deduplicates in-flight `CompileCGU` calls sharing an identical `ObjectKey` while compiling distinct `SliceHash` keys concurrently; if a leader panics (including `panic(nil)` under `GODEBUG=panicnil=1`) or exits abnormally via `runtime.Goexit`, waiting callers receive a non-nil error (never `(nil, nil)`), the leader's panic propagates untouched, and the in-flight slot is cleared for clean retry. When Phase 0 wires disk-backed L3 object storage, `ObjectFlight` should share immutable artifact references (cached file path + content digest) across waiters rather than cloning full object byte slices per waiter so concurrent cold builds avoid $O(\text{waiters} \times \text{objSize})$ allocation fan-out. A plan miss does not invalidate independent L3 entries with unchanged inputs. L4 uses `dag.LinkKey` over ordered content digests for every selected object, archive and other link input; configuration includes linker identity, input names/order-sensitive options, scripts, flags and ABI. Skip linking only on a verified output hit, or restore a verified cached output. An IPA hit alone cannot skip linking a changed object.

### Fast Stat-First Warm Dirty Check & Content Revalidation Rules
Warm builds maintain a local stat-to-SHA-256 index keyed by **`(dev, ino, ctime_ns, mtime_ns, size)`** plus a per-entry **`smudged`** flag (analogous to racy-git protection) so unchanged files skip re-hashing while guaranteeing zero stale hits even on coarse-granularity filesystems:
- **Metadata Change Forces Re-Hash**: Any difference in `dev`, `ino`, `ctime_ns`, `mtime_ns`, or `size` triggers a full SHA-256 content digest recomputation (atomic rename updates `ino`/`ctime`; in-place write updates `ctime` even if `mtime` is subsequently restored).
- **Write-Time Racy-Tick Marking (`smudged`)**: When recording a newly hashed file into the stat index at `recordTime`, if `recordTime - ctime < tickMargin` (e.g., within 2 s or the filesystem's observed timestamp quantum), or if `ctime` is unavailable / has coarse precision (`nsec == 0`), the entry is stored with **`smudged = true`**. This closes the coarse-tick race where a second same-length write occurs inside the *same* `ctime` tick as the first hash and restores an earlier `mtime`, followed by a much later build (where `now - mtime` is already large): because the entry was marked `smudged` at record time, the later build MUST re-hash content bytes and clears `smudged` only after observing a non-racy timestamp with matching content.
- **Read-Time Racy-Window Guard & Explicit Revalidation**: Any entry with `smudged == true`, `now - ctime < tickMargin`, `now - mtime < tickMargin`, virtual `-overlay` files, generated outputs, or `-a` / `-verify-cache` builds always recomputes SHA-256 directly from file bytes.
- **Required Cache Test Coverage**: Unit tests in `internal/dag` must cover: (1) same-length content replacement with restored `mtime` (`os.Chtimes`); and (2) **same-tick coarse-timestamp rewrite** (two same-length writes inside the same `ctime` tick with restored `mtime`, followed by a later build after advancing past the racy window), asserting that the smudged entry forces re-hashing and never serves a stale artifact.

Clean non-smudged entries hit the stat index. Measure the one-line `http-json` rebuild under the migration gate below; the proposed ~150–200 ms is a target.

### Multi-Application Concurrent Builds, Conflict Isolation & Cross-Process Cache Reuse

Modeled directly on official Go's `cmd/go/internal/cache`, `cmd/go/internal/lockedfile`, and `cmd/go/internal/work` (adapted where LLVM codegen and Stage 3 IPA change the cost trade-off), multiple `llgo build` / `llgo test` invocations running simultaneously on the same machine MUST never corrupt artifacts, clash on output files, or needlessly duplicate heavy builds:

1. **Per-Invocation Private `WorkDir` & Atomic Final Output Publishing**:
   - Every build session creates a private temporary directory (`$GOTMPDIR/llgo-build*`, matching `cmd/go`'s `Builder.WorkDir`) for all CGo intermediates, temporary object/bitcode files, and linker response files. Two concurrent builds never write to the same scratch path.
   - Final user-requested outputs (`-o <path>`) are written to a sibling temp file in the destination directory and committed via atomic `os.Rename`, preventing partially written executables and `ETXTBSY` races when one process executes a binary while another rebuilds it.
2. **Two-Tier Content-Addressed On-Disk Cache (`ActionID -> OutputID`, 256 Shards `00..ff`)**:
   - Mirrors `GOCACHE` by separating mutable action index entries (`<ActionID>-a`) from immutable content-addressed payload files (`<OutputID>-d`, hashed by SHA-256 of payload bytes) across `00`–`ff` subdirectories:
     - **Publish Order & Atomicity**: Payload `<OutputID>-d` is written via same-directory `CreateTemp` → full SHA-256 check → `Close` → atomic `os.Rename` **before** publishing `<ActionID>-a` (also via temp + atomic `os.Rename`, improving on in-place `OpenFile`/`Truncate` against crashes and concurrent `os.Remove`). Any reader observing `<ActionID>-a` is guaranteed to see a complete, verified `<OutputID>-d` (treating `ETXTBSY` on an already-present executable content file as a clean hit, matching `cmd/go`).
     - **Zero-Copy Artifact Handles**: Cache lookups return immutable `ArtifactRef{Path string, Digest [32]byte}` handles pointing directly to `<OutputID>-d` (matching `cmd/go`'s `cache.GetFile` / `OutputFile` and `llgo2`'s `DoObj`), avoiding per-waiter multi-megabyte `[]byte` copies.
3. **In-Process & Cross-Process Deduplication (Avoiding Both Deadlocks and Heavy Duplicate Compiles)**:
   - **In-process** (e.g. `llgo test ./...`, `llgo build ./cmd/a ./cmd/b`): Unified DAG action merging (`actionCache`) plus `dag.ObjectFlight` guarantee any identical `ObjectKey` compiles strictly once per session.
   - **Cross-process ordinary user packages (L1/L2/L3)**: Follows `cmd/go`'s lock-free principle — no coarse global build lock across processes (preventing cross-process deadlocks and slow-peer head-of-line blocking). Atomic temp+rename guarantees zero cache corruption even if two processes race on the exact same user package during a brief cold window.
   - **Cross-process heavy shared artifacts (`runtime` sharded `.a`, `KeepAllSafeStd` stdlib `.o`, toolchain/SDK downloads)**: Because cold-compiling `runtime` or `net/http` with LLVM `-O2` is far heavier than `cmd/compile`, heavy shared keys coordinate across processes via per-key OS file locks (`flock` / `LockFileEx`, automatically released by the OS kernel on crash or `SIGKILL`, leaving zero stale lock files) with a **lock → re-check cache → compile-on-miss → atomic publish** sequence. Two concurrent cold builds of `app1` and `app2` therefore compile shared `runtime` and safe-stdlib packages once and reuse the published artifacts immediately.
4. **Safe Concurrent Cache Expiration (`Trim`)**:
   - Follows `cmd/go/internal/cache.DiskCache.Trim` invariants so one process trimming the cache never deletes files in active use by another concurrent build:
     - `markUsed` throttles `os.Chtimes` updates to at most once per `mtimeInterval` (`1h`) to avoid inode-write storms;
     - `trim.txt` is updated **before** scanning via `lockedfile.Transform` (checking `trimInterval = 24h`) so simultaneous CI jobs do not stampede into duplicate directory trims;
     - Eviction deletes only entries whose `mtime` is older than `now - trimLimit - mtimeInterval` (default `5 days + 1h`), guaranteeing any file recently `Get` or `Put` by a live sibling process survives until that process exits.
5. **Cross-Application Reuse Matrix, Reproducibility Audit & `LLGOCACHEPROG`**:
   - **Maximum Reuse Across Concurrent Applications (`app1` & `app2`)**: L1 `ExportData` and L2 `Canonical goir`/`RawSummary` are 100% shared across all apps, tests, and `-ldflags -X` variants; L3 `KeepAllSafeStd` packages share one `.o` whenever consumed direct-callee facts and whole-program codegen flags (`HasCCallback`, build config) match; ordinary L3 packages share across apps whenever `ProgramFacts.SliceHash(pkgPath)` matches; L4 precompiled `runtime` `.a` and ThinLTO disk caches share across projects bucketed by `Target+Coro+GC+GCRoot+Opt+GoMinor`.
   - **Reproducibility Verification (`-verify-cache` / `LLGODEBUG=cacheverify=1`)**: Mirrors `GODEBUG=gocacheverify=1` — forces `Get` misses and verifies on `Put` that recomputed `OutputID` and `Size` match existing entries, catching non-deterministic IR/CGU emission or missing cache-key inputs in CI.
   - **External / Remote Cache Protocol (`LLGOCACHEPROG`)**: Supports the Go 1.24+ `GOCACHEPROG` JSON-over-stdio protocol so CI farms and multi-container builds can plug in shared remote or daemon-backed caches with zero changes to compiler stages.

---

## 4. Deterministic `lir`-Level SSA CGU Sharding

To maximize multi-core utilization on large packages (`net/http`, `reflect`, `encoding/json`, user monoliths) without sacrificing deterministic builds or L3 cache hits:
- **Ownership & Sharding Boundary**: Stage 6 `lower.Run` emits one verified package-level `*lir.CGU` (treated as read-only after handoff). At Stage 7 entry, the deterministic CGU sharder partitions large package CGUs into `K` shard `*lir.CGU`s and runs `shard.Verify()` on each emitted shard before handing it to `backend.Backend.CompileCGU` (cleanly independent of LLVM IR internals). Small packages below the shard threshold bypass sharding and pass their verified package `*lir.CGU` directly.
- **Deterministic Partitioning**: Functions and their private helpers are assigned to `K` shards (bounded by function/instruction budget) via stable hash of canonical symbol name — adding/editing one function never reshuffles unrelated shards.
- **Internal Symbol Promotion**: Cross-shard references to package-internal functions/globals are promoted cleanly to `Hidden` linkage with deterministic mangling; COMDAT/LinkOnceODR deduplication handles shared RTTI/thunks across shards without duplicate symbols.
- **Bounded Small-Package Bypass**: Small packages (`< shard threshold`) remain single-CGU to avoid cross-CGU optimization loss and file I/O overhead.

---

## 5. Streaming `packages.LoadGraph` + Unified Priority Build & Test DAG (`internal/dag`)

All compilation, linking, and test execution tasks run on **one unified priority-heap DAG scheduler** fed by `packages.LoadGraph` (Proposal `01`):

```text
Node Classes & Priority Order (highest priority first):
  1. RunTest        (priority 0)         -- executes test binary the instant it links!
  2. Link           (priority 1)         -- links exe / test bin immediately when deps finish
  3. CGU Codegen    (priority 2 + depth) -- heavy critical-path shards scheduled earliest
  4. Package MidEnd (priority 3 + depth) -- Stage 4-6 (opt -> coro -> lower)
  5. Front + GoIR   (priority 4 + depth) -- Stage 1-2 (parse -> types.Config.Check -> canonical goir -> drop AST/types.Info)
```

### Key Scheduling, Memory Controls & Build Observability
1. **Non-Blocking Streaming Memory Release**: Because `packages.Config.LoadGraph` returns only lightweight metadata and file paths (5–20 ms), `internal/dag` runs Stage 1–2 per package in parallel and **immediately drops `*ast.File` and `*gotypes.Info` after Stage 2**, drops `goir` after Stage 6, and drops `lir` CGUs right after Stage 7 emits `.o`.
2. **Pipelined `llgo test ./...` & Sound Cross-Test Artifact Sharing**: Test packages never wait for every other test package to finish compiling before running. As soon as test binary `pkgA.test` finishes linking, `RunTest(pkgA)` executes concurrently alongside remaining compilations:
   - **Always Shared Across All Test Binaries**: Stage 1 `L1 ExportData` and Stage 2 `Canonical goir.Package` + `L2 RawSummary` (100% program-independent).
   - **Assumption-Keyed Sharing (`ProgramFacts.SliceHash`)**: Stage 4–7 `.o`/`.a` artifacts of a shared dependency `p` are reused between `a.test` and `b.test` **if and only if** `factsA.SliceHash("p") == factsB.SliceHash("p")` (verified by [internal/ipa/ipa_test.go](../../internal/ipa/ipa_test.go)), preventing unsound reuse when `a.test` devirtualized an interface call in `p` that becomes polymorphic in `b.test`.
3. **Critical-Path Weighting**: Nodes are prioritized by downstream fan-out and historical/estimated compile weight so heavy bottlenecks (`runtime`, `net/http`, `reflect`) start at `t = 0`, eliminating single-core straggler tails.
4. **Dual-Tier Concurrency & Memory Backpressure**:
   - **Light Pool** (`GOMAXPROCS` workers): `packages.LoadGraph`, `parser`, `types.Check`, `goir`, `opt`, `coro`, `lower` (low RAM, high CPU parallelism).
   - **Heavy Pool** (bounded worker semaphore tuned to `min(Jobs, RAM_Budget / PerCGUBudget)`): LLVM `CompileCGU`, ThinLTO, and heavy links — limits concurrent backend work.
   - All stages share a byte budget for in-flight actions. Estimate weight from package/instruction counts, root and live-set sizes, and backend/link estimates. Admit an action only if its weight fits the remaining budget; an unestimated or oversized action reserves the full work budget and runs alone. Large mid-end functions use this admission path even when a light worker is available.
   - The session reserves a shared 256 MiB FIFO for L1/L2 entries and a separate 64 MiB FIFO for IPA plans by default. Charge resident bytes, replace/evict under the session lock, and bypass storage for entries larger than their pool. Size the work budget from the remaining process allowance; a byte estimate is not a hard process RSS bound. Record observed process-tree peaks.
5. **Chrome/Perfetto Build Tracing (`-debug-trace <file.json>`)**: Emits structured Chrome Trace / Perfetto JSON timelines covering every DAG stage, cache hit/miss, CGU shard, link, and test execution for zero-guesswork build-time profiling.

---

## 6. Full Go CLI Parity, Verification Tools & Release Packaging (`cmd/llgo` + `build/` + `cmd/chore`)

### 6.1 Retained & Full-Parity CLI (`cmd/llgo`)
- **Core build/run/test**: `build`, `run`, `install`, `test`, `ir`, `obj`, `cmptest` (with `-gen` golden `llgo.expect` generation), `size` (`-size`, `-size-format=text|json`, `-size-level=full|module|package`), `clean` (`-cache`, `-testcache`, `-modcache`), `env` (`-json`, `-changed`, `-w`, `-u`, `-target`), `version` (`-C`, `-m`, `-v`, `-json`), `bug` (`-n`).
- **Device & Debug workflows**: `flash`, `monitor` (live serial panic symbolization), `debug` (4 backends), `gdb`, `lldb`.
- **Toolchain tools (`llgo tool`)**:
  - `llgo tool compile` — drop-in `cmd/compile` interface supporting `-o`, `-p`, `-I`, `-lang`, `-e`, `-complete`, `-std`, `-goexperiment`, `-d`, enabling direct execution of **GOROOT `test/errorcheck` compiler diagnostic suites**.
  - `llgo tool symbolize` — post-mortem symbolization for external `.pcln` and stripped binaries.
  - Other `llgo tool <name>` commands delegate cleanly to the matched Go toolchain.
- **Standard `go` Passthrough with Recursion Guard**: `fmt`, `doc`, `mod`, `work`, `fix`, `generate`, `get`, `list`, `vet` delegate cleanly to the real `go` binary with `-target` env propagation and recursion protection (`LLGO_INTERNAL_GO_TOOL=1`).
- **Standard Go Flag Compatibility**: Full `GOFLAGS` quoted-flag parsing, `-C dir`, `-a`, `-n`, `-x`, `-v`, `-work`, `-p`, `-trimpath`, `-tags`, `-mod=readonly|vendor|mod`, `-modfile`, `-modcacherw`, `-overlay <json>`, `-gover`, `-pgo=auto|off|<cpu.pprof>` (Stage 4 Go pprof inlining), `-llvmpgo=off|generate|<indexed.profdata>` (Stage 7 LLVM IR PGO), `-ldflags` (`-X`, `-k`, `-s`, `-w`, `-extld`, `-extldflags`), `-gcflags` (`-N`, `-l`, `-m`, `-d=converthash=qy`), `-exec <xprog>`, `-timeout`, `-compiler-verbose`/`-cv`, `-goroutine-stack-size`/`-pthread-stack-size`.
- **Full `llgo test` Flag Suite**: `-c`, `-v`, `-json`, `-run`, `-skip`, `-list`, `-bench`, `-benchtime`, `-benchmem`, `-count`, `-cpu`, `-parallel`, `-failfast`, `-shuffle`, `-timeout`, `-cover`, `-covermode=set|count|atomic`, `-coverpkg`, `-cpuprofile`, `-memprofile`, `-memprofilerate`, `-blockprofile`, `-blockprofilerate`, `-mutexprofile`, `-mutexprofilefraction`, `-trace`, `-fuzz`, `-fuzztime`, `-fuzzminimizetime`, `-fuzzcachedir`, `-vet`, `-args`.

### 6.2 Automated CI Quality Tools (`cmd/chore`) & Release Packaging
- **`cmd/chore/check_std_symbols`**: Audits all public Go stdlib packages under `test/std` to verify exported symbols are behaviorally exercised (not merely blank-assigned).
- **`cmd/chore/linkname_audit`**: Verifies 100% GOROOT `//go:linkname ... runtime.*` contract coverage on every target Go minor version (1.24–1.27+).
- **Self-Contained Multi-Platform Release Packaging**: Automated release bundles for `darwin/{arm64,amd64}`, `linux/{amd64,arm64}`, and `windows/{amd64,arm64}` shipping the `llgo` binary, bundled dynamic libraries (resolved via `@loader_path`/`$ORIGIN` rpath), `targets/`, and embedded runtime overlays so users unpack and run with zero manual library path setup.

---

## 7. LLGo2 Migration Measurements

Use the workloads and output checks from [the pinned benchcmp harness](https://github.com/cpunion/llgo2/tree/13f4a17dc2184058e6d9e47046330eec795edc4f/bench/cmd/benchcmp). Record Go / LLGo2 / NewGen on the same host, target, GOROOT, corpus, concurrency and compatible optimization settings. Record revisions, LLVM version, flags, cache state, repetitions and spread. Use matching `-O2` for throughput and `-Oz` with equivalent stripping for size. Keep a separate column for each compiler and metric; investigate repeatable regressions against LLGo2 before marking a workload at parity.

| Phase 0 workload | Measurements and checks |
|---|---|
| `fmt-literal` | Empty local and shared caches: cold wall time, packages entering Stage 2/codegen, stripped bytes, byte-identical output. Report a shared-stdlib warm start separately. |
| `http-json` *(perf baseline)* | Keep unmodified pinned `http-json` source for apples-to-apples cold/warm wall time and stripped bytes against `llgo2@13f4a17`. From identical warm snapshots measure no edit, an entry constant edit (`buildRev`), a private dependency body edit, and an imported inline body edit, recording decoded packages, IPA runs, rebuilt CGUs, and links. |
| `http-json-check` *(warm correctness + EH)* | Executable fixture [internal/dag/testdata/httpjsoncheck/main.go](../../internal/dag/testdata/httpjsoncheck/main.go) (verified under stock Go by [internal/dag/httpjsoncheck_test.go](../../internal/dag/httpjsoncheck_test.go)): **invokes** the registered JSON handler via `httptest`, asserts the serialized JSON `rev` changes across the entry constant edit (`buildRev=1` → `2`, catching stale-object reuse), and explicitly triggers and verifies a `panic`/`recover` handler path. |
| `prod-async-svc-32w` | Throughput, P99 latency, allocations/op and a non-suspending control path with zero coroutine-frame allocations. |
| `gc-live-500k` | Runtime peak RSS, GC pause and elapsed time. Separately sample peak compiler process-tree RSS including LLVM/linker children during cold builds of this case and `http-json`. |
| `llgo2` regression gates *(ABI / cache / escape / GC / Stage 4 / large-agg / concurrent cold test)* | (1) 1-word `*funcval` layout (`unsafe.Sizeof(func())`, `struct { F func(); B byte }`, `func → any → func`, `reflect.Value.Call`); (2) consecutive `A → B → A` `-X dep.Version` warm builds verifying distinct outputs (`A`/`B`/`A`), L2 & unrelated L3 hits, and full hit on return to `A`; (3) double-entry shared-stdlib (`KeepAllSafeStd`) full-closure reuse across entries with different interface implementations (matching clean rebuilds bit-for-bit) AND partial-shared invalidation when a non-shared direct callee flips `MaySuspend`; (4) simultaneous cold start of two test binaries sharing an `ObjectKey` compiling strictly once via `dag.ObjectFlight` (plus leader panic/retry safety); (5) non-inlined cross-package read-only `[]byte(s)` (zero-copy) and 2-return-value selective pointer flow (`allocs/op`) with conservative coarse-summary fallback; (6) GC cold-branch shrink-wrap positive/negative cases (hot entry zero TLS/shadow-push when only cold branch has safepoint; entry push allowed when both branches need roots) plus a 64-bit Native `-coro=stackless` A/B comparison of `-gc-root=precise-shadow` vs. `-gc-root=hybrid-native` (throughput, stripped bytes, LLVM compile time) AND a `GOMAXPROCS=1` detached-in-C `M` GC survival test (M1 enters C holding a live Go object, detaches `P`, M2 acquires `P` and triggers `runtime.GC()`, M1 returns from C and reads the original object intact); (7) Stage 4 post-inline/closure cases (byte load/store combining, post-inline loop safepoint elimination, ordinary non-coro closure loop immutable-env hoisting, `MaySuspendWithStaticParams` pure higher-order callbacks); (8) large-array (`[4096]uint64`) by-address LIR shape + LLVM stage time & peak RSS; (9) 2-symbol coroutine ABI & runtime verification: (a) independent-caller full Go ABI parity passing a slice with `len != cap` and a distinguishable callback via both direct call and `reflect.Call`; (b) zero coroutine-dispatch entry check, zero `$coro` cross-package symbol, hoisted dominating `tlsPtr`, reducible initial loop, and post-handoff `tls.suspFrame = nil` clearing on C unwind; (c) cross-package repeated child re-suspension (child suspends twice consecutively, parent consumes final result once and runs parent `defer` once); (d) long-lived parent repeatedly suspending on child calls verifying bounded `cframe` arena high-water mark via O(1) size-classed slot reuse; and (e) `$resume` hot/cold A/B measurement across both loop-suspending (`HasLoopSuspend()`) AND single-entry-suspend + heavy post-suspend compute workloads (per-request latency, stripped binary size, and LLVM stage time). Also record standalone frontend load/typecheck allocs & peak RSS, dev-build LLVM vs. link wall-time breakdown, and per-workload Go-first runtime binary sizes (native `println`, `wasm-println`, and WASI app suite). |

As the targets come online, replay the native size, execution, compatibility and Wasm suites from the [LLGo2 external-suite audit](https://github.com/cpunion/llgo2/blob/13f4a17dc2184058e6d9e47046330eec795edc4f/doc/benchmarks/llgo-test-benchmarks-audit.md), then the embedded flash/static-RAM and emulator cases. Keep the original LLGo2/Go differences visible in individual workloads. Contract tests exercise cache boundaries today; the three-way results require an executable NewGen pipeline.
