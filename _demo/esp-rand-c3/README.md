# esp-rand-c3

C3 `crypto/rand` hardware-entropy probe. It opens an exclusive SAR window
through the radio entropy provider, calls `crypto/rand.Read`, closes the
window, and prints the byte count plus an FNV-1a checksum (no raw random bytes
are printed).

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang \
  -target esp32c3-flash-basic -obin -o rand-c3.bin .
```

Run on a C3 board (SAR/RF entropy is not modeled in emulation). Expected
marker: `rand: OK bytes 32 fnv <value>`. See `_demo/esp-rand-fail-c3` for the
fail-closed path when no provider is available.
