# esp-psram-s31

ESP32-S31 PSRAM read/write bandwidth probe. It allocates a 2 MiB slice on
the Go heap (which lives in PSRAM on this target), writes a round-dependent
pattern, reads it back, and prints the elapsed times and a checksum per round.

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang \
  -target esp32s31-f-flash -obin -o psram-s31.bin .
```

Flash the app image at the factory partition offset of the board's partition
table (`0x10000` on the IDF 6.3-dev layout). With the default 20 MHz PSRAM
bus clock the three rounds print `write_ms 168..171`, `read_ms 99` and sums
`-35651584`, `-39845888`, `-44040192`.

The PSRAM timing preset in `targets/device/esp/esp32s31-psram.c` is already
the 200 MHz one (`MR0` read latency 4, `MR4` write latency 1, 25/11 dummy
bits), so raising `PSRAM_BUS_MHZ` to 200 (MPLL 400 / 2) is a one-line change.
Measured on the S31 2101 board at 320 MHz CPU: `write_ms 43`, `read_ms 51`
with the same checksums, i.e. about 3.9x faster writes and 1.9x faster reads.
Keep the bus at 20 MHz while CPU frequency can drop below 150 MHz (DFS or
the 40 MHz XTAL light-sleep park): the MSPI AXI FIFO requires
`cpuMHz*4 >= psramMHz*3`, and the MSPI speed-mode sync has to be wired into
the CPU frequency switch and run cache-safely before 200 MHz can be enabled
with automatic light sleep.
