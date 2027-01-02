# esp-rand-fail-c3

Negative control for bare-metal `crypto/rand`: without an active trusted
entropy provider, `crypto/rand.Read` must fail closed (fatal/abort) and must
never fabricate bytes.

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang \
  -target esp32c3-flash-basic -obin -o rand-fail-c3.bin .
```

Run on a C3 board or emulator. Expected: the program stops at
`rand-fail: start` (fail-closed abort); the marker
`rand-fail: UNEXPECTED SUCCESS` must never appear. The trusted path is covered
by `_demo/esp-rand-c3`.
