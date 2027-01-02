# esp-psram-s31

ESP32-S31 PSRAM bandwidth and stress probe. It allocates a 2 MiB slice on
the Go heap (which lives in PSRAM on this target) and checks the PSRAM clock
path end to end:

- baseline write/read bandwidth and a full-buffer pattern verify at 320 MHz;
- a CPU frequency walk `80 <-> 160 <-> 320` MHz through `pm.SetCPUFreq`,
  verifying the whole buffer after every switch: the MSPI speed-mode sync
  lowers the PSRAM bus clock before the CPU clock drops below 150 MHz and
  restores 200 MHz once it is back;
- automatic light sleep through `pm.Configure`: the CPU parks on the 40 MHz
  XTAL, which lowers the PSRAM bus clock too, and the buffer is verified
  again after the wake;
- concurrent goroutines writing and verifying the buffer while another
  goroutine keeps switching the CPU frequency.

The PSRAM timing preset in `targets/device/esp/esp32s31-psram.c` is the
200 MHz one (`MR0` read latency 4, `MR4` write latency 1, 25/11 dummy bits)
and `PSRAM_BUS_MHZ` is 200 (MPLL 400 / 2). The MSPI speed-mode sync in
`pkg/esp/sleep/sleep_mspi_esp32s31.go` runs around every CPU clock switch
(DFS in `pkg/esp/pm` and the light-sleep park in `pkg/esp/sleep`) and
rewrites both PSRAM controller bus clocks through the cache-safe helper in
`pkg/esp/sleep/sleep_s31.c` (caches frozen, code and stack in SRAM).

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang \
  -target esp32s31-f-flash -obin -o psram-s31.bin .
```

Flash the app image at the factory partition offset of the board's partition
table (`0x10000` on the IDF 6.3-dev layout). Expected markers: `psram: base320`
with ~43 ms write / ~51 ms read (200 MHz bus), `psram: DFS OK`,
`psram: idle sleeps delta` with a non-zero count, `psram: LIGHTSLEEP OK`,
`psram: CONCURRENT OK` and `psram: DONE`.
