# pkg/esp — bare-metal ESP32 packages for llgo

Pure Go register drivers for the ESP32 targets in this tree, running on the
llgo bare-metal runtime with no FreeRTOS and no ESP-IDF project scaffolding.
All packages are compiled with the target build tags (`esp32c3`, `esp32s3`,
`esp32s31`, plus `esp`), and the bare-metal implementations are guarded by
`llgo && baremetal`.

## Ported packages

| Package | Targets | Notes |
|---|---|---|
| `esperr` | all | Shared `errors.Is`-compatible sentinel error model |
| `internal/mmio` | C3, S3, S31 | Volatile 32-bit MMIO accessors and cycle counter; C accessors in sibling `mmio.c` |
| `internal/gdma` | C3, S3, S31 | AHB-GDMA register helper (used by I2S) |
| `gpio` | C3, S3, S31 | GPIO direction, level, pull, and interrupt helpers |
| `uart` | C3, S3, S31 | UART initialization, read/write, configuration |
| `i2c` | C3, S3, S31 | I2C controller driver |
| `spi` | C3, S3, S31 | SPI master driver |
| `i2s` | C3, S3, S31 | I2S peripheral driver |
| `adc` | C3, S3, S31 | ADC oneshot/read support |
| `temp` | C3, S3, S31 | Internal temperature sensor |
| `touch` | S3, S31 | Capacitive touch sensor; C3 returns `ErrUnsupported` |
| `ledc` | C3, S3, S31 | LEDC PWM driver |
| `rmt` | C3, S3, S31 | RMT transmit/receive driver |
| `pcnt` | S3, S31 | Pulse counter; C3 returns `ErrUnsupported` |
| `chipinfo` | C3, S3, S31 | eFuse model/revision/MAC and SPI flash JEDEC ID via RDID |
| `dac` | S3, S31 | 8-bit DAC API (S3 RTC DAC on GPIO17/18; S31 LP_DAC) |

The remaining higher-level packages from the old branch (`lcd`, `camera`,
`twai`, `wdt`, `nvs`, `fs`, `sdcard`, `usbhost`, `ota`, network/radio and
Bluetooth) are not ported yet: they import `time` or `sync`, which the new
architecture's bare-metal runtime does not yet provide.

## Source layout and build tags

Standard packages expose a target-neutral API in `<name>.go`, a host stub in
`<name>_stub.go` (or equivalent), bare-metal backends in
`<name>_baremetal*.go`, and per-chip register tables in
`<name>_regs_esp32*.go` guarded by the chip tag. Host tests use fake register
windows and run with plain `go test`; chip-tagged register tests run with
`go test -tags esp32c3` / `esp32s3` / `esp32s31`.

This tree has no `LLGoFiles`/`LLGoPackage` directives. llgo automatically
collects native source files that sit directly in the package directory, so C
helpers live next to their Go package and carry a build constraint, for
example `pkg/esp/internal/mmio/mmio.c`:

```go
//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)
```

The sibling collector compiles every C file in the directory on every target,
independent of the file's build constraint. Packages with chip-specific C
helpers therefore use unique exported symbol names per chip and preprocessor
architecture guards; see `pkg/esp/chipinfo/chipinfo_esp32*.c`.

`pkg/esp/rmt` converts millisecond wait budgets to `mmio.Cycles` ticks through
the board-provided `llgoTimeTicksPerUs` hook (C3 40/160 MHz, S31 320 MHz, S3
240 MHz), matching the cycle source selected by `mmio.c`.

## Verification

```sh
go test ./pkg/esp/...
go test -tags esp32c3 ./pkg/esp/...
go test -tags esp32s3 ./pkg/esp/...
go test -tags esp32s31 ./pkg/esp/...
```

A target build smoke (using a built `llgo` binary) can import `gpio`, `uart`,
and `rmt` and build for `esp32c3` with `-force-esp-clang`; the generated ELF
links the sibling `mmio.c` accessors and the board hooks.
