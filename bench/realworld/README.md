# LLGo 4-Dimension Real-World Benchmark Suite

Self-contained benchmark harness comparing **LLGo**, **official Go**, and
**Clang `-O3`** across four real-world dimensions using paired ABBA sampling,
isolated temporary caches, and deterministic output verification.

## Dimensions

1. **Dim 1 (`web`) -- Real Web / JSON / Template Service (Go vs LLGo `-O2`)**
   - HTTP/1.1 loopback (`127.0.0.1`) + JSON encode/decode + `text/template`
     render + 8 concurrent workers (2,000 measured requests after 200 warmup).
   - Reports throughput (`req/s`), average latency (`us/req`), P99 latency
     (`us`), process `MaxRSS`, and stripped `-O2` binary size.
2. **Dim 2 (`compute`) -- Compute and C FFI Interop (Go vs LLGo `-O3` vs Clang `-O3`)**
   - Pure compute: `nbody`, `bsearch_1m`, `fib`.
   - C interop: `ffi_call_nonblocking` (`#cgo nocallback`) and
     `export_callback` (pure-leaf `//export` C->Go callback).
   - Verifies identical checksums across all three toolchains; compiles Clang
     FFI/callback helper translation units separately without LTO to preserve
     real cross-TU C ABI call boundaries.
3. **Dim 3 (`size`) -- Binary Size Spectrum (Stripped `-O2` and `-Oz` vs Go & Clang `-O3`)**
   - Reuses existing `benchmark/binary_size/println/main.go` (`hello`) and
     `benchmark/binary_size/fmtprintf/main.go` (`fmt_const`), plus medium
     `net_http_client`, and optional large `cmd/llgo` self-host
     (`--include-selfhost`).
   - Reports stripped file size and Mach-O/ELF section breakdown (`__text`,
     `__rodata`, `__data`, PCLN/metadata).
4. **Dim 4 (`build`) -- Build Speed (LLGo `-O2` vs `go build`)**
   - Empty-cache cold builds (`hello`, `json+fmt`), warm incremental `-O2`
     rebuild after a 1-line source edit (`json+fmt`), and warm cache relink
     after removing the output binary (`json+fmt`).

## Usage

```bash
# Run all 4 dimensions (auto-builds ./cmd/llgo in an isolated temp dir)
go run ./bench/realworld --dims=all --rounds=3

# Run selected dimensions and export JSON + Markdown reports
go run ./bench/realworld \
  --dims=web,compute,size,build \
  --rounds=3 \
  --llgo=/path/to/llgo \
  --go=go \
  --clang=clang \
  --json-out=/tmp/realworld.json \
  --md-out=/tmp/realworld.md

# Include cmd/llgo self-host in Dim 3
go run ./bench/realworld --dims=size --include-selfhost

# Run fast unit and fixture compile tests
go test -count=1 ./bench/realworld/...
```

## Methodology

- **Paired ABBA execution**: 2-way `[A, B, B, A]` and 3-way
  `[A, B, C, C, B, A]` schedules repeated for `--rounds` rounds (`2 * rounds`
  samples per target), canceling linear thermal and load drift.
- **Robust statistics**: Reports median, IQR (`Q3 - Q1`), and `min..max`.
- **Isolated temp caches**: Every measured benchmark build uses dedicated
  temporary `GOCACHE` and `LLGO_CACHE` directories and leaves zero files in the
  repository tree (auto-building `./cmd/llgo` when `--llgo` is omitted reuses
  the caller's Go build cache into a temp output binary).
