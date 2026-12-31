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
```

The image prints one `BENCH <name> iters=<n> cycles=<c> checksum=<x>` line per
benchmark and ends with `BENCH end`. `clock.c` uses the C3 performance counter
CSR `0x7e2` on RISC-V and Xtensa `ccount` on S3.
