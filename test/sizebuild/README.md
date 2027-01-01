# Size-build correctness regressions

Run from the repository root:

```sh
python3 test/sizebuild/runtest.py
python3 test/sizebuild/runtest.py --target=native
python3 test/sizebuild/runtest.py --target=wasi
python3 test/sizebuild/runtest.py --target=emscripten
python3 test/sizebuild/runtest.py --target=cortex-m-mps2
python3 test/sizebuild/runtest.py --target=esp32c3
```

With no `--target` argument (`--target=auto`), the runner verifies the native
lane and also runs the WASI lane whenever `wasmtime` or `wasmer` is installed.
The runner builds its own LLGo executable unless `--llgo /path/to/llgo` is
provided, and isolates cache state with `-cache-dir` (override with
`--cache-dir`).

Coverage per lane:

- **Native**: builds and runs `benchmark/binary_size/*` fixtures with `-Oz`,
  `-Os`, `-lto=thin`, `-lto=full`, and `-size -size-format=json`; verifies `-Oz`
  with Full LTO reduces code size relative to `-O0`; verifies cold (`-a`) vs
  warm cache parity, `encoding/binary` and `encoding/json` output parity against
  `go run`, environment mutation, stdout pipe/SIGPIPE behavior, shared-helper
  cache switching between pure and panicking programs, and single/multi-goroutine
  panic tracebacks.
- **WASI**: builds and runs `benchmark/binary_size/*` and
  `test/wasm/reflect-method-value` under `-target=wasi` with `-Oz`, `-Os`,
  `-lto=thin` (and `-lto=full` when supported by the host `wasm-ld`), validating
  Wasm `-size -size-format=json` reports, cold/warm cache parity, codec parity,
  environment handling, and pure-vs-panic cache switching under `wasmtime` or
  `wasmer`.
- **Emscripten**: verifies `-target=emscripten` (Wasm32) and
  `-target=emscripten-memory64` (Wasm64) `-Oz` builds produce valid `.wasm`
  modules and JSON size reports.
- **Embedded (`cortex-m-mps2`, `esp32c3`)**: verifies `-Oz` ELF generation,
  JSON size reports, and (when `qemu-system-arm` is installed for
  `cortex-m-mps2`) semihosted QEMU execution.

The runner's unit tests run with:

```sh
python3 -m unittest discover -s test/sizebuild -p '*_test.py'
```
