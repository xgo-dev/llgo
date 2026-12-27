# Source coverage

LLGo's native test runner supports Go source coverage:

```sh
llgo test -cover ./...
llgo test -covermode=count -coverprofile=cover.out ./...
llgo test -p=4 -covermode=atomic -coverpkg=./... -coverprofile=cover.out ./...
go tool cover -func=cover.out
go tool cover -html=cover.out
```

`-covermode`, `-coverpkg`, and `-coverprofile` imply `-cover`. The default mode is `set`; `count` records execution counts, and `atomic` supports concurrent counter updates. Coverage flags may appear before or after package arguments. Arguments after `-args` are passed to the test binary unchanged.

Without `-coverpkg`, reports select the packages under test. Package patterns use the selected Go toolchain's package loader, including build tags, modules, workspaces, and target settings. Test source files are not instrumented. Packages without tests follow the selected Go version's behavior. The coverage summary and profile contents for older Go releases can differ from current Go, just as they do with `go test`.

Relative profile paths are resolved from the invocation directory, or from `-outputdir` when specified. `-c` builds an instrumented test executable without creating the requested profile; run that executable with `-test.coverprofile=cover.out` to collect one. `-coverprofile` cannot be combined with `-fuzz`.

During managed coverage runs, `-gocoverdir` and raw `-test.gocoverdir` / `-test.coverprofile` overrides are rejected: the runner owns each process's private output paths and merges the fragments into `-coverprofile`. Standalone executables produced with `-c` still accept the test binary flags directly.

`-v` and `-json` include the coverage output in normal test output. JSON uses the selected Go toolchain's `test2json`. `testing.CoverMode`, `testing.Coverage`, and `runtime/coverage` share the standard library's registry and reporting code. In particular, Go's test coverage metadata writer is initialized during `M.Run` teardown; writer APIs called before that point have the same limitations as in Go. A covered test executable that exits from `TestMain` without running tests can emit data to `GOCOVERDIR` through its exit hooks.

## Application coverage

`llgo build -cover` instruments a native executable for integration testing, following [Go's application coverage workflow](https://go.dev/doc/build-cover):

```sh
llgo build -covermode=atomic -o app ./cmd/app
mkdir coverage-data
GOCOVERDIR="$PWD/coverage-data" ./app
go tool covdata percent -i=coverage-data
go tool covdata textfmt -i=coverage-data -o=cover.out
go tool cover -html=cover.out
```

By default, application coverage includes command-line roots and their dependencies in the main module (including workspace main modules), but not external-module or standard-library dependencies. `-coverpkg` overrides that selection, even when it excludes the main package. `-covermode` and `-coverpkg` imply `-cover` for both commands. `-coverprofile` remains a test-only flag; application runs emit Go's binary metadata/counter files, which `go tool covdata` can combine across multiple executions or convert to the text profile format.

An unset `GOCOVERDIR` produces Go's warning without preventing application execution. Normal return from `main` and calls to `os.Exit`, including nonzero exits, emit counters; an unrecovered panic does not flush them, matching Go. The generated native entry calls the coverage exit hook only when coverage is enabled, after `main` (and its deferred calls) returns and before Windows process termination. Test mains continue to use their test teardown protocol; ordinary application mains use `cfile.InitHook(false)` or the selected older Go equivalent.

## Implementation and invariants

The loader discovers the package graph first. Before the shared parse/type-check pass, independent `go tool cover` invocations run under the build's existing `-p` limit. Their generated sources are installed as stable, package-specific overlays. The subsequent SSA, backend, archive, link, and test work continues through the existing build scheduler. `-debug-trace=trace.json` includes `coverage <package>` worker spans alongside the later stages.

The selected GOROOT supplies both the instrumentation tool and the coverage runtime. Go 1.20's combined source/variable output and Go 1.20–1.22's legacy runtime callbacks are handled separately from the current protocol. Unsupported fixup strategies, counter modes, and package-ID tables fail explicitly.

Cgo packages are instrumented before cgo rewrites their original Go sources, then their generated inputs are refreshed with the same build flags and target environment. This excludes generated ABI wrappers and argument-checking closures from user statement counts and preserves Go's source coordinates. Packages containing only declarations can emit empty standalone metadata files; these are omitted from the cross-package manifest, as in `cmd/go`.

Each instrumented package registers its metadata and a static table of counter ranges before its user variable initializers. These references keep the counters alive through native linking and ThinLTO/Full LTO; no object-format-specific counter sections are needed. Only package initialization mutates the runtime counter registry. Ordinary binaries do not import coverage reporting packages or invoke coverage tools; their exit hook remains unset.

Whole-package runtime replacements can discard original globals and initialization while retaining original generic functions. For such packages, original-source counters live in a small unpatched synthetic package, explicitly initialized by the test main. Profiles describe the Go sources selected by the loader, after source overlays have been applied. LLGo's additional runtime and injected standard-library implementation files are not coverage targets of `-coverpkg=all`: they are compiler implementation inputs outside that Go package graph. Replaced GOROOT code that does not execute does not gain artificial hits. In particular, an injected implementation must not be reported under a nonexistent GOROOT filename.

Generated overlay names are stable, and their contents participate in existing package fingerprints. Identical covered builds reuse archives; changing counter mode changes the generated sources and metadata. Unaffected packages can still share archives across different `-coverpkg` selections. Original source coordinates are preserved in profiles.

Every test process gets its own coverage directory and profile fragment. For `-coverpkg`, static metadata from selected test roots is ready before tests start, following `cmd/go`'s auxiliary metadata behavior. Other selected dependencies contribute when linked into a test executable. The final profile has one mode header; validated fragments are appended under a lock, including fragments produced by failing tests. A shared output filename does not serialize test processes.

## Scope and validation

This implementation enables native host test and application executables. Wasm and embedded/emulator targets reject coverage explicitly until their runners can transport coverage files reliably. C archive/shared-library build modes also reject coverage: they need a defined host-controlled flush lifecycle rather than a Go executable's exit hooks. Fuzz-guidance instrumentation is not included.

`go test ./internal/build -run '^TestCoverage'` exercises exact Go profile comparisons for all three modes, multi-package selection and no-test packages, JSON events, cache reuse/isolation, LTO retention, writer APIs, early exit, and failing test profiles. Two already-linked test processes use a rendezvous to detect accidental serialization by a common `-coverprofile`, without mistaking a peer's compilation time for serialized execution. Protocol validation and concurrent fragment merging have separate unit tests. Protocol integration tests use O0 to limit repeated optimization work; dedicated ThinLTO/Full LTO cases use O2, and the native core CI matrix also exercises the default Os mode.

`TestCoverageBuildAgainstGo` compares application profiles against `go build -cover` for all three modes, default main-module selection, explicit dependency/external-module selection, and ThinLTO/Full LTO. It combines repeated runs through `go tool covdata`, verifies normal return and nonzero `os.Exit`, and checks the missing-directory warning and unrecovered-panic behavior. Entry-module tests check hook ordering on Linux, macOS, and Windows without adding any hook to an uninstrumented executable.

The differential cases explicitly include main in `-coverpkg`: the local Go 1.27 reference did not emit counter files when main was excluded. LLGo retains reporting hooks in an unselected main without adding its statements to the profile; `TestCoverageBuildUncoveredMain` separately verifies this behavior so dependency-only selection cannot silently lose its data.

## CI reports

`test/coverageprobe` and its imported `testdata` helper have `//go:build llgo` constraints. Before upload, CI requires both files to contain executed and deliberately unexecuted statements in the profile. This verifies collection by the LLGo lane and selection of imported `testdata` packages; ordinary host Go tests do not select these sources. Their two files should also appear under Codecov's `llgo-tests` flag. Source coverage is not a count of executed test cases: `_test.go` files remain excluded, as in Go.

The existing native LLGo core lanes collect atomic coverage in the same test invocation by setting `LLGO_TEST_COVERPROFILE=coverage-llgo.txt` and `LLGO_TEST_COVERPKG=github.com/xgo-dev/llgo/test/...` for `dev/test_go_version.sh`. The package pattern includes helpers exercised by another package's tests, but only within the selected test dependency graph. The lanes upload only that profile with Codecov's `llgo-tests` flag. This does not add jobs, repeat the tests, or expand the core package selection to the full compatibility suite. As with Go, `_test.go` files themselves are not instrumented.

Host `go test` still runs the repository tests, but its uploaded profiles exclude every source under `test/`. Those filtered profiles use the `go-tests` flag; the compiler-only dev LTO profiles retain their existing flag. Explicit file lists and disabled upload discovery prevent incidental child-process profiles from mixing the two sources. `test/go` is no longer globally ignored in Codecov, so its ordinary source files can contribute LLGo coverage without host Go results inflating it.

## Baremetal pkg/esp coverage

`pkg/esp` is measured in three separate scopes so the large baremetal and C
surfaces are not hidden by the host-compiled Go files:

- **M1 host Go**: the Go files a host `go test` compiles (untagged files, host
  stubs and the `esp32s31`/`esp32c3` register files when tagged). This is the
  scope behind Codecov's `esp` flag (`pkg/esp/**`, project target 90%,
  default patch target 80%). CI runs both the untagged suite and the
  target-tagged suites.
- **M2 baremetal-tag Go**: files compiled only under
  `llgo && baremetal && esp32s31` or `esp32c3` + `esp32c3flash` (radio,
  bluedroid, lwip, mmio and the per-chip wrappers). CI gates that these
  profiles at least type-check; they are not in the M1 coverage numbers until
  host tests can supply the C symbols their `//go:linkname` declarations pull.
- **M3 C**: the `_wrap/*.c`, `_wrap_s31/*.c` and `bluedroid/_wrap/*.c` sources.
  `llgo -cover` does not instrument C and embedded targets reject coverage, so
  these files are outside the Go profiles. They are currently gated by the
  demo build matrix, the `cl` build-only link tests, the bluedroid symbol
  boundary test and the esp-emu golden runs.

Commands:

```sh
# M1: host Go, default host build
go test ./pkg/esp/... -coverpkg=./pkg/esp/... -coverprofile=esp-m1.out

# M1: target-tagged host Go (adds the register/timing test files)
go test -tags esp32s31 ./pkg/esp/... -coverpkg=./pkg/esp/... -coverprofile=esp-m1-s31.out
go test -tags esp32c3 ./pkg/esp/... -coverpkg=./pkg/esp/... -coverprofile=esp-m1-c3.out

# M2: baremetal-tag type-check gates
go build -tags "llgo baremetal esp32s31" ./pkg/esp/...
go build -tags "llgo baremetal esp32c3 esp32c3flash" ./pkg/esp/...

# Link and emulator gates
bash dev/test_esp_demos.sh
LLGO_EMBED_TESTS=1 go test ./cl -run 'TestS31BTOnlyLink|TestS31WifiLink|TestC3WifiLink' -count=1
LLGO_EMBED_TESTS=1 ESP_EMU=/path/to/esp-emu go test ./cl -run 'TestS31PeriphGolden|TestS31InitSmokeGolden' -count=1
```
