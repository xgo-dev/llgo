# Running and replaying compiler actions

[Proposal #3420](https://github.com/xgo-dev/llgo/issues/3420) separates the
[build driver](../../internal/dag) from the [compiler](../../internal/compiler).
The driver selects files, prepares CGo inputs, resolves imports, schedules work,
manages the caches, selects object shards, and links the program.

| Compiler operation | When the driver requests it | Result |
| --- | --- | --- |
| `CompilePackage` | For one package with resolved dependencies | Type exports, frozen GoIR, package summary and assembly metadata |
| `AnalyzeProgram` | Once per entry on an IPA plan miss | Program facts and per-package hashes for invalidation |
| `GenerateCode` | Lower a package using its program facts, then emit the required shards | Verified LIR followed by LLVM IR, objects or bitcode |

An unchanged package may need new machine code if the reachable interface
implementations change. The per-package hash decides whether the cached code
can be reused. Lowering still needs the actual program facts and may request
imported function bodies. A standalone runtime unit can have its own analysis.

## Choosing an execution mode

`build`, `run`, `install`, `test` and `ir` accept `-compiler-mode`. Set
`GOFLAGS=-compiler-mode=exec` for an LLGo invocation to select a default
that explicit command-line flags can override. The default mode,
`inprocess`, passes frozen inputs directly. `exec` starts a child for each
compiler action, including each shard emission. Both use the same pass
implementations and cache keys. Use different, empty cache directories to
measure cold builds. Reuse a cache to check interoperability.

```sh
llgo build -v -compiler-mode=inprocess -cache-dir=.cache-a -O2 .
llgo build -v -compiler-mode=exec      -cache-dir=.cache-b -O2 .
llgo build -v -compiler-mode=exec      -cache-dir=.cache-a -O2 .
```

The verbose log includes child count, bytes sent and received, and cumulative
time starting children (`compiler_spawn`). This sum can exceed elapsed time
when children start concurrently. A fully cached build can launch zero
compiler children, in which case the metrics omit the child counters.

The installed CLI invokes its own `llgo tool compile -action` entry point so
that the tool versions match. The standalone `llgo-compile -action`
speaks the same private protocol. Frames carry a version and checksum.
The worker requests imported bodies and package exports on demand. It can
read immutable cached exports directly. For explicit packagefiles the
driver still reads and validates the input files before compilation. It
sends small export sets inline to avoid extra round trips. For larger sets
it sends package names first and supplies the bytes as the type checker
needs them, including dependencies referenced by imported types.
A child failure fails the action, with no switch to another mode.

## Compiling one package

For a standalone Go file with no imports, run the following commands.

```sh
llgo tool compile -p example.com/lib -emit=export -o lib.exp lib.go
llgo tool compile -p example.com/lib -emit=package -o lib.llpkg lib.go
```

Both explicit forms support `-compiler-mode` and `-e`. With `-e`, syntax
errors are reported across all selected files before the action fails.
For dependencies pass
`-importcfg imports.cfg` with `packagefile example.com/lib=/path/to/lib.exp`
entries for the LLGo L1 exports. A full package contains the frozen GoIR
needed before analysis. Existing diagnostic invocations and plain `-o` keep
their previous behavior. Use the build driver to prepare CGo and embedded
inputs. The binary formats are private to the matching LLGo toolchain.

## Replaying a build action

```sh
llgo build -x -work -O2 -compiler-mode=exec .
```

`-x` reports executed actions, including shard emission. `-work` prints
`WORK=...` and retains inputs in a private directory. Use both flags to
print replay commands for the package, plan and LLVM actions. Shard
emission is logged only. A cache hit needs no recording. Use a fresh `-cache-dir` to capture
all stages. Copy the whole work directory to replay elsewhere. Set `WORK`
to its new location and substitute the manifest name printed for your package.

```sh
llgo tool compile -replay "$WORK/0006-llvm.json" -emit=llvm -o main.ll
llgo tool compile -replay "$WORK/0006-llvm.json" -compiler-mode=exec -o child.ll
cmp main.ll child.ll
```

The manifest selects `package` (full GoIR), `plan` (IPA facts), or `llvm`
(unsplit package IR before object sharding). A code generation capture
contains the original frozen package, analysis facts, lowering options and
the imported bodies used by that invocation. Replay preserves the effective
backend settings, including the optimization level used for a standalone
runtime unit. The driver resolves `LLGO_NO_DSTACK` once for both the
object cache key and the recorded lowering options. LLVM IR replay uses the
recorded Clang version and flags to check backend identity without running
Clang or reopening an LLVM profile. When comparing with `llgo ir`, pass `-g` to both commands to
align their debug information. Replay uses no source checkout,
module graph or shared build cache. It does not rerun assembly or linking.
An incompatible capture version or a missing or damaged input fails before
the output is replaced.

Use trusted recordings and the same LLGo executable that captured them. Checksums detect damaged
files but do not authenticate the manifest. Recordings may contain source,
embedded data and local paths. Review before sharing and remove the private
directory when finished.
