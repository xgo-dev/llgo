# Binary size workloads

These fixed programs keep LLGo binary-size measurements comparable across
linker and PCLN packaging changes. The comprehensive linker/PCLN matrix is
maintained by `llgo-test/benchmarks`; `benchmark/baseline` reuses the three
smallest workloads for the per-commit lightweight size and timing gate.

- `cprintf`: the smallest C-library hello world, using only `lib/c.Printf`.
- `println`: a hello world using the built-in `println`.
- `fmtprintf`: a hello world using `fmt.Printf`.
- `texttemplate`: a heavier standard-library program using `text/template`.
- `nilfault`: an import-free abnormal path that dereferences a nil pointer.

The first four programs must exit successfully with their expected output.
`nilfault` must exit unsuccessfully with a nil-pointer diagnostic in every
mode; for `external`, check it once with the sidecar present and once after the
sidecar has been removed. The runtime integration suite separately verifies
that a hardware-fault signal path never starts sidecar I/O.

Size reports for `-pclntab=external` must record the executable and its
`.pclntab` sidecar separately, with their sum shown explicitly. Run every
linker/PCLN variant at the same output path: DWARF records paths, so changing
the output path can otherwise make byte counts look different even when two
flag combinations have equivalent code-generation semantics.

External PCLN is built from the final linked entry and PC-line sites. Dead
function and PC-line records are removed together with unused strings, and
function indexes and hash tables are rebuilt before writing the sidecar. To
check this optimization, compare normal and Full-LTO `cprintf` and `fmtprintf`
builds with `-pclntab=external -ldflags=-w`, recording the sidecar's function,
PC-line and site counts as well as its bytes. The executable's text bytes must
remain unchanged.

Embedded native executables use the same final-site liveness and ownership
checks. When records can be removed, the build regenerates only the synthetic
entry object's metadata and relinks, then verifies the live set against the
original catalog. This reclaims the bytes reserved for dead entries and adds
one link when pruning is needed. Size builds can also use the compact runtime
funcinfo layout, which packs record fields, deduplicates file and name pairs,
front-codes the string table in 16-entry blocks, and uses 16-bit symbol indexes
when they fit. Builds without entry sites,
library modes and named targets retain their existing policy.

This initial matrix applies to native Darwin/Linux executable builds;
generation, archive/shared, and fixed-target policies are outside this
benchmark.

Native Linux DWARF is zlib-compressed by default. Include an explicit
`-ldflags=-compressdwarf=false` control when comparing debug-information
volume, and distinguish executable size from compressed DWARF section size.
Darwin DWARF measurements must include a separately generated dSYM when
reporting complete debug artifacts. Size-optimized main executables restrict
automatic dynamic exports independently of DWARF; this preserves debugger
metadata and runtime PCLN. The default optimization level, LTO selection, and
development-only Go global-DCE policy are unchanged.

The comparison matrix is the Cartesian product of
`embedded|external|none` and these linker groups: default, `-w`, `-s`, and
`-s -w=false`. Native Linux/Darwin `-s` removes ordinary symbols after PCLN
finalization. Check that `-s` is smaller than `-w`, and that `-s -w=false`
preserves usable DWARF while reducing executable symbol overhead. ELF retains
dynamic symbols and debug sections when requested; Mach-O retains required
dynamic-binding entries and generates a matching `.dSYM` before stripping.
Record the complete dSYM bundle separately and include it in debug totals.

For WASI, compare each workload with the same compiler/toolchain and final
Binaryen `wasm-opt -Oz` pass. Record both the linked module and the final file,
then run the final file under the supported Wasmer runner. Keep three separate
columns: default, dev `-deadcodedrop`, and dev
`-deadcodedrop -lto=full -globaldce=false`. Full LTO otherwise selects the
existing LLVM GoGlobalDCE path, so those results are a different configuration.
Do not add `-s` to this comparison.

Optimized Wasm executables discard unused scalar global stores and safe blank
map initialization, preserving operand effects and potential panics. Globals
containing GC pointers remain roots even without explicit reads. Native inputs
with unknown references disable this analysis. Original dev DCE also clears
method metadata for types outside its interface/reflection domain; observable
method sets and structural metadata remain intact. WASI executables without
address-based `FuncForPC` entries prune embedded PCLN against linked function
names only when the name map covers every imported and defined function.
Sparse maps retain all records. Emscripten, library outputs and entry-bearing PCLN retain their current
packaging policy. `dev/test_wasm_wasi_threads.py` and
`dev/test_wasm_wasi_lto.py` check initialization, map/reflect behavior and source
locations, including an unrecovered panic, across the default and LTO paths.

## Startup and literal formatting

Optimized WASI executables can omit Go runtime startup and instrumentation when
all reachable initializers and functions are proven to need no Go allocation,
panic handling, callbacks or scheduler. The proof accepts restricted integer
and boolean operations, string values, print/println and constant C strings
passed to a no-argument C printf. Unknown
calls, recursion, external inputs/exports, owner-local globals, linker overrides,
coverage hooks, debugger frames and non-WASI targets retain the full runtime.
Package cache keys include this decision; development-only DCE flags retain
their existing policy.

Constant `fmt.Printf` and `fmt.Sprintf` calls with no formatting arguments
can use a literal path that decodes `%%`. At `-Oz`, the compiler can also
specialize constant formats with built-in strings, booleans and integers
passed as individual arguments. It accepts `%s`, `%t`, `%b`, `%d`, `%o`,
`%x`, `%X` and `%v`, with optional zero padding and widths through 99.
`Println` and `Sprintln` specialize the same scalar argument types.

The `fmtprintf-scalars`, `fmtprintf-struct` and `fmtprintln-struct` cases
exercise typed default formatting, including floating-point and complex
values, arrays and structs. The `println-scalars` and `println-fields` cases
exercise builtin output with scalar operands and fields of a concrete struct.
Compare the same source and output with Go and TinyGo for each target.
The `fmtprintf-dynamic-format` case takes a float format such as `%.2f`
from argv. The `fmtprintf-dynamic-type` case takes either a float or a string
through a private function's `any` parameter.

Eligible closed size builds also use the concrete default-value renderer for
constant `Printf` formats containing `%v`, `%%` and equivalent unmodified
scalar verbs (`%d`, `%s`, `%t`, `%g`), and typed `Println` calls.
Formatting methods, unresolved interfaces and spread arguments keep the
general formatter. The scalar verb path continues to handle widths and flags
in its supported subset. `Fprintf` preserves
its caller identity for arbitrary Writers. Stdout calls use the current
`os.Stdout` and preserve byte counts and errors. The literal and scalar
specializations are disabled at `-O0` and with logical debugger frames.

WASI `fmt.Print`, `Printf` and `Println` pass a private writer to the existing
formatting functions. Its underlying pointer is the `os.Stdout` value captured
before formatting. The writer exposes only `Write`, which avoids retaining
other `*os.File` methods when formatting is their only reachability path. The
write still uses `os.File.Write`, and debugger builds use the standard source.

Closed `-Oz` builds can generate concrete formatters for `fmt.Sprintf("%v", value)`,
supported constant `fmt.Printf` formats, and `fmt.Println` with supported
operands. WASI Wasm32 uses size-mode wasm-opt. Development
builds also support Emscripten J32/J64, macOS arm64 and Linux amd64/arm64 with
`-Oz -lto=full -deadcodedrop -globaldce=false`. Emscripten also requires
size-mode wasm-opt. The built-in Cortex-M and ESP32-C3 targets support the
pass with `-Oz -lto=full -deadcodedrop` and their standard boot inputs.
Thin LTO, external linking, coverage and debug information disable the pass.
It supports scalars, arrays, slices, structs, maps with compound keys, pointers,
channels and `unsafe.Pointer`. Formatting methods and unresolved interfaces
keep the generic path. With `-v`, `llgo: retain generic fmt` identifies an open
link, a foreign entry point or a reachable general formatter.

With `-Oz -lto=full -deadcodedrop`, eligible executable entry packages can
specialize `encoding/binary` `Size`, `Encode` and `Decode` for fixed layouts,
and `encoding/json` `Marshal` for supported static shapes. Typed `Unmarshal`
also requires the JSON v2 experiment on Go 1.26 or later. Dynamic uses and
custom JSON methods keep the general codec. `-v` reports a selected
specialization as `llgo: specialize fixed-size binary encoding` or
`llgo: specialize statically typed JSON codec`.

The internal `llgo.size.native` and `llgo.size.embedded` source profiles
provide the stdout writers on supported native and embedded size builds.
The compiler selects a lighter writer when link analysis proves the program
cannot observe changes to the standard descriptor. Other calls keep the
usual `os.Stdout` path.

For size comparisons, report linked bytes and final optimized bytes separately,
with the same Binaryen version and flags for each compiler. Include JavaScript,
manifest and symbol sidecars in deployment totals where present; a minimal WASI
result does not establish parity for fmt, browser or embedded workloads.
