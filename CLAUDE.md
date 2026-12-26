# LLGo Project Guide

This document describes the LLGo NewGen (`dev`) architecture, directory layout, and development workflows.

## Architecture Overview

LLGo NewGen is a pure-Go 7-stage ahead-of-time Go compiler targeting LLVM IR (zero CGo, zero GOROOT source patches, minimum target Go 1.24+):

1. **Public Pure-Go Packages (zero LLVM / CGo / `internal/*` transitive deps)**:
   - `diag` - Structured diagnostics (`Span`, stable error codes, `Bag`)
   - `target` - Target `Spec`, ABI/data-model descriptors, JSON board presets (`targets/`)
   - `directive` - Authoritative `#3337` (`//llgo:*`, `//llgointernal:*`), `#cgo llgo`, and C-call safety parsing
   - `toolchain` - Split Go (`ResolveGo`) and native LLVM/Clang/LLD (`ResolveNative`) discovery
   - `types` - `go/types` wrapper, `structs.HostLayout`, and L1 binary `ExportData` codec
   - `packages` - Pure-Go streaming `LoadGraph` / `Load` package loader
   - `build` - Programmatic build/test API decoupled via `build.Driver`
2. **CLI & Driver**:
   - `cmd/llgo` - Main `llgo` CLI (`build`, `run`, `test`, `ir`, `version`, `env`, etc.)
   - `internal/dag` - Priority Action DAG scheduler, 4-layer Early-Cutoff cache, and build orchestration
   - `internal/testrun` - Package test discovery, `_testmain.go` synthesis, and test binary runner
3. **7-Stage One-Way Compiler Pipeline (`internal/`)**:
   - **Stage 1 & 1.5**: `internal/parser`, `internal/cgo`, `internal/specialize`
   - **Stage 2 (Layer-1 GoIR)**: `internal/goir`, shared `internal/ssa`, `internal/bitvec`, `internal/rtcontract`
   - **Stage 3 (Pure-Metadata IPA)**: `internal/ipa`
   - **Stage 4 (Single-Pass Opt)**: `internal/opt` (`opt/devirtualize`, `opt/inline`, `opt/escape`, `opt/prove`)
   - **Stage 5 (Concurrency Lowering)**: `internal/coro`
   - **Stage 6 (Monotonic Lowering -> Layer-2 LIR)**: `internal/lower` (`lower/typelayout`, `lower/staticdata`, `lower/reflectdata`, `lower/liveness`, `lower/dwarfgen`, `lower/target`) -> `internal/lir`
   - **Stage 7 (Backend & Link)**: `internal/backend`, `internal/backend/llvm` (`llvm/cabi`), `internal/plan9asm` (`github.com/xgo-dev/p9ir`), `internal/linker`
4. **Go-First Runtime**:
   - `internal/runtime/gc` - Shared compiler/runtime ABI contracts (`GCModeCaps`, `CoroFrameABI`, `ShadowFrame`, `TLSLayout`) and formal BFS models
   - `internal/runtime/overlay` - Embedded 3-package Go overlay (`_files/runtime`, `_files/plugin`, `_files/runtime_cgo`)
5. **Formal Verification**:
   - `verify/lean/` - Pinned Lean 4 core-lib proofs (zero Mathlib, axiom-audited in CI)
   - `internal/arch_test.go` - Mechanical one-way import-layer boundary gate

## Build, Test & Validation Commands

Always bound Go GC memory during full test runs (`GOMEMLIMIT=2GiB GOGC=50`).

```bash
# Format check
gofmt -l $(go list -f '{{.Dir}}' $(go list ./... | grep -v '^github.com/xgo-dev/llgo/dev/'))

# Full race test suite (matches .github/workflows/newgen.yml)
GOMEMLIMIT=2GiB GOGC=50 go test -race -count=1 $(go list ./... | grep -v '^github.com/xgo-dev/llgo/dev/')

# Architecture boundary guardrail
GOMEMLIMIT=2GiB GOGC=50 go test -count=1 ./internal -run TestNewGenImportLayerBoundaries

# Formal verification (Go checkers & BFS models, zero skips allowed)
GOMEMLIMIT=2GiB GOGC=50 go test -race -count=1 -v -run '^TestFormal' \
  ./internal/goir ./internal/lir ./internal/lower/liveness ./internal/ipa \
  ./internal/dag ./internal/lower ./internal/coro ./internal/runtime/gc \
  ./internal/runtime/overlay

# Static analysis & cross-builds
GOMEMLIMIT=2GiB GOGC=50 go vet ./...
GOOS=linux GOARCH=386 GOMEMLIMIT=2GiB GOGC=50 go build ./...
GOOS=js GOARCH=wasm GOMEMLIMIT=2GiB GOGC=50 go build -tags=llgo.wasm.emscripten,llgo.wasm.emscripten.memory64 ./...

# Build llgo CLI
GOMEMLIMIT=2GiB GOGC=50 go build -o llgo ./cmd/llgo
```

## Coding Conventions

- Keep individual `.go` files concise and modular (aim for <= 750 lines per file).
- Preserve strict one-way layer boundaries enforced by `internal/arch_test.go`.
- Use `-cache-dir=...` or `LLGO_CACHE=...` when overriding the LLGo build cache.
- Reference test suites live under `test/{std,goroot,go,simd,cgo,...}`, `_cmptest/`, `_demo/`, and `benchmark/`.
