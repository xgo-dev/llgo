# esp-perf-dev

Bare-metal performance harness for the dev architecture. Same operation set,
iteration counts, and checksums as the RISC-V and S3 performance artifacts.

Build (with an llgo binary built from this tree and `LLGO_ROOT` pointing at
this checkout):

```sh
LLGO_ROOT=$PWD/../.. /path/to/llgo build -force-esp-clang -target esp32c3-flash-basic \
    -goroutine-stack-size 8192 -obin -o bench-c3.bin .
LLGO_ROOT=$PWD/../.. /path/to/llgo build -force-esp-clang -target esp32s3 \
    -goroutine-stack-size 8192 -obin -o bench-s3.bin .
LLGO_ROOT=$PWD/../.. /path/to/llgo build -force-esp-clang -target esp32s31-flash \
    -goroutine-stack-size 8192 -obin -o bench-s31.bin .
```

The image prints one `BENCH <name> iters=<n> cycles=<c> checksum=<x>` line per
benchmark and ends with `BENCH end`. `clock.c` uses the C3 performance counter
CSR `0x7e2` on ESP32-C3, the standard `cycle` CSR on ESP32-S31, and Xtensa
`ccount` on S3. The S31 baseline uses the soft-float `esp32s31-flash` target
so all benchmark checksums match the C3/S3 reference set; the hard-float
`esp32s31-f-flash` target is also buildable but its float32 ABI is not used
for this baseline.
