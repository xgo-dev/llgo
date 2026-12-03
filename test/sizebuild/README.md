# Size-build correctness regressions

Run from the repository root:

```sh
python3 test/sizebuild/runtest.py --target=wasi
python3 test/sizebuild/runtest.py --target=esp32c3
python3 test/sizebuild/runtest.py --target=cortex-m-mps2
LLGO_WASM_WORKERS=1 python3 test/sizebuild/runtest.py --target=emscripten --browser
python3 test/sizebuild/runtest.py --target=native
```

The runner builds its own development LLGo. Pass `--llgo /path/to/llgo` to
reuse an existing development build. The WASI lane verifies that
`-Oz -lto=full -globaldce=false` enables production Go reachability pruning
and preserves formatter caller identity and panic/recover during thread startup.
It also verifies that the standalone value formatter handles compound values
and reports that it was selected. The codec probe uses
`-deadcodedrop -globaldce=false` with Full LTO. It checks fixed-size and mixed
`encoding/binary` calls on WASI, Emscripten and supported native Linux and macOS
builds. When the standard library uses the v2-backed legacy JSON API, the probe
also compares typed JSON decoding and error behavior with Go. Emscripten needs
Node with `LLGO_WASM_WORKERS=1`. `--browser` also runs the probe in Chrome.
WASI requires Wasmer (`wasmer`, or `WASMER=/path/to/wasmer`) with threads and
standard exception handling. It builds and
runs C printf and println with off/full/ThinLTO and fmt.Printf with full LTO, first forcing
compilation and then permitting package-cache reuse. The existing worker-defer
fixture checks Go panic/recover, Goexit, and C setjmp/longjmp with both full and
ThinLTO. A full-LTO build of the threaded-GC fixture also checks goroutines,
panic/recover during collection, C blocking, and arena growth.

Before that matrix, a shared helper is built in a pure program, a panicking
program, and the pure program again. This verifies that cached packages retain
the correct runtime policy and panic source locations. The pure case also checks
NUL/Unicode text, booleans, signed/unsigned integer limits and stderr routing.

Wasmer runs with `--enable-exceptions --enable-simd --stack-size=1048576`
and the same source and `/tmp` volumes as the main WASI acceptance runner.

The ESP32-C3 lane checks C-only `-deadcodedrop` firmware compilation before and
after cache reuse, then runs C printf and a Full LTO Go `fmt.Printf` build in QEMU.
It also runs `fmt.Printf` with `-Oz` on the SPI flash layout. The SPI flash
and Cortex-M3 lanes verify allocation-free `println`, stdout and deadline
behavior, reflective fields and methods, and codec output in QEMU.
Pass `--esp32c3-go-root` for each additional Go toolchain to run the `fmt.Printf`
probe against its standard library.

The runner's failure diagnostics have a short host-only regression:

```sh
python3 -m unittest discover -s test/sizebuild -p '*_test.py'
```
