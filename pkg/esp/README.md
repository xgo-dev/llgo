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
| `es8311` | C3, S3, S31 | ES8311 I2C audio codec: init, sample-rate/MCLK dividers, DAC volume, mic gain and mute; transport interface for host tests (board demo: `_demo/esp-audio-s31`) |
| `adc` | C3, S3, S31 | ADC oneshot/read support |
| `temp` | C3, S3, S31 | Internal temperature sensor |
| `axp2101` | all (transport; host tests) | AXP2101 PMIC (I2C 0x35) read-only status, battery voltage/percent and charging state; xatom board support |
| `qmi8658` | all (transport; host tests) | QMI8658 6-axis IMU (I2C 0x6B) init and raw accel/gyro sample reads; xatom board support |
| `ml307` | all (transport; host tests) | ML307Y 4G AT transport with DTR/power control, AT/ATI/GMR/CEREG queries and OneMO MIPOPEN/MIPSEND/MIPCLOSE TCP URC parsing; xatom board support |
| `radar` | all (parser; host tests) | CEM5861G-M11 24 GHz radar frame parser (checksum, 0x8100 target fields) and UART2 stream reader; xatom board support |
| `xatom` | all (pin map; host tests) | xatom ESP32-S3 board pin constants and GPIO/I2C bring-up helpers (power hold GPIO39, PA GPIO41, key GPIO5, I2C3/2, audio/4G/radar pins) |
| `touch` | S3, S31 | Capacitive touch sensor; C3 returns `ErrUnsupported` |
| `ledc` | C3, S3, S31 | LEDC PWM driver |
| `rmt` | C3, S3, S31 | RMT transmit/receive driver |
| `pcnt` | S3, S31 | Pulse counter; C3 returns `ErrUnsupported` |
| `chipinfo` | C3, S3, S31 | eFuse model/revision/MAC and SPI flash JEDEC ID via RDID |
| `wallclock` | C3, S3, S31 | Settable bare-metal wall clock anchored via `runtime.SetWallTime` (SNTP/TLS) |
| `dac` | S3, S31 | 8-bit DAC API (S3 RTC DAC on GPIO17/18; S31 LP_DAC) |
| `wifi` | C3 flash, S31 flash, S3 | Wi-Fi radio binding, trusted hardware entropy, STA/SoftAP/APSTA (C3: SAR/RNG + C3 blobs, STA/SoftAP/APSTA and WPA2 SoftAP verified on hardware; S31: LP TRNG + shared S31 radio/Bluetooth OSAL, STA and SoftAP verified on hardware; S3: WDEV RNG, STA/SoftAP/APSTA verified in esp-emu and on hardware, WPA2 SoftAP verified on hardware) |
| `lwip` | C3 flash, S31 f-flash, S3 | Bare-metal lwIP 2.2.0 netif/DHCP stack; shares the radio arena and registers station netif hooks (S3 uses the PSRAM heap window or a 24 KiB SRAM fallback) |
| `net` | C3 flash, S31 f-flash, S3 | Bounded-quantum TCP/UDP sockets over lwIP, with `esperr` transport sentinels and relative-ms deadlines |
| `tls` | C3 flash, S31 f-flash, S3 | mbedTLS 4.1.1 client over the lwIP non-blocking socket ABI; fail-closed hardware entropy, wall-clock certificate dates, TLS 1.2/1.3, `Dial`/`Read`/`Write`/`Close`/`State` (S3 C allocations route to the radio arena; host-only `net.Conn` adapter) |
| `ws` | all (host tests); C3/S31/S3 on device | Pure-Go RFC 6455 WebSocket client over the transport `Conn` interface; SHA-1/base64 in-package, automatic ping/pong and close handshake |
| `sntp` | C3 flash, S31 f-flash, S3 | SNTP client over `pkg/esp/net` UDP; anchors `pkg/esp/wallclock` / `runtime.SetWallTime` |
| `internal/mbedtls` | C3, S3, S31 (archives) | Prebuilt mbedTLS 4.1.1 archives and headers (`_lib` RV32IMC, `_lib-f` RV32F, `_lib-s3` Xtensa) with reproducible build scripts and MANIFEST |
| `internal/blobs/esp32s31` | S31 (vendored) | ESP-IDF v6.1.1 S31 radio/Bluetooth/Wi-Fi headers, archives and extraction/build scripts |
| `opus` | C3, S3, S31 | Fixed-point Opus codec binding (encode/decode S16 PCM, packet-loss concealment, bitrate/complexity/frame-size ctls); prebuilt archives via `internal/opus` |
| `internal/opus` | C3, S3, S31 (archives) | Prebuilt fixed-point Opus archives and headers (`_lib` C3/S31 soft-float, `_lib-f` S31 hard-float, `_lib-s3` Xtensa) with MANIFEST |
| `wakenet` | S31 f-flash, S3 psram/flash | ESP-SR WakeNet wake-word engine over the prebuilt `internal/espsr` archives; loads the flash `model`/`srmodels` container and feeds 16 kHz S16 chunks (S31 runs the engine on core 1, S3 on core 0) |
| `internal/espsr` | S31 f-flash, S3 (archives) | Prebuilt esp-sr/wakenet/esp-dl archives, headers, build scripts and MANIFEST; dev weak shims and `_sbrk` pool keep allocations off the Go heap |
| `bmperf` | C3, S3, S31 | Bare-metal cycle counter and spin helpers |
| `internal/flash` | C3, S3, S31 | Cache-safe SPI flash read/write/erase (ROM primitives in sibling C) and ESP-IDF partition table lookup |
| `ota` | C3 flash, S31 f-flash, S3 psram/flash | OTA application update: partition/otadata handling, streaming image validation (chip, flash mode, checksum, SHA-256) and HTTP(S) download via `pkg/esp/net`/`tls`; host-testable fake flash and connections |
| `espnow` | C3 flash, S31 flash, S3 | ESP-NOW peer/send/receive binding over the vendor `libespnow.a` stack; static C ring + Go pump, host-testable state machine; S31 starts the shared wifi poller for TXQ service; S3 uses the shared Xtensa glue (C3↔S3 hardware exchange verified) |
| `ble` | C3 flash, S31 (`esp32s31-f-flash-radio`), S3 | BLE central/peripheral API (scan, connect, GATT client/server, advertising); C3 and S3 use NimBLE, S31 uses Bluedroid, host-testable state machines; host builds use the honest stub |
| `bt` | S31 (`esp32s31-f-flash-radio`) | Classic Bluetooth Bluedroid API: lifecycle, SPP server data channel, GAP discovery and event mailbox; shares the S31 BTDM/Bluedroid stack with `ble`; host-testable state machines |
| `bt/a2dpsink` | S31 (`esp32s31-f-flash-radio`) | A2DP sink profile over `bt` (PSRAM PCM ring, decoded audio drain); host-testable state machine |
| `bt/a2dpsrc` | S31 (`esp32s31-f-flash-radio`) | A2DP source profile over `bt` (PSRAM PCM ring, SBC streaming); host-testable state machine |
| `bt/avrc` | S31 (`esp32s31-f-flash-radio`) | AVRCP controller profile over `bt`; host-testable state machine |
| `bt/hfpclient` | S31 (`esp32s31-f-flash-radio`) | HFP hands-free client profile over `bt` (HCI SCO audio); host-testable state machine |
| `internal/nimble` | C3 flash, S3 (sources/headers) | Vendored ESP-IDF v6.1.1 NimBLE host, tinycrypt and C3/S3 BTDM controller/VHCI/NPL glue; links `libbtdm_app_flash.a`/`libbtbb.a` |
| `internal/bluedroid` | S31 (`esp32s31-f-flash-radio`) | Shared S31 BTDM/Bluedroid OSAL, CLIC/coex/arena glue, BLE and classic-BT adapters |
| `internal/radio` | C3 flash, S31 flash, S3 (Wi-Fi + BLE) | Wi-Fi/Bluetooth radio OSAL and driver glue over the vendored blobs |
| `nvs` | C3, S3, S31 | NVS v2 key-value store on a flash partition (pure-Go store engine, fixed default offsets when no partition table entry names an NVS partition) |
| `fs` | C3, S3, S31 | Copy-on-write flash filesystem: Format/Mount on a partition or explicit offset, Open/Read/Write/Seek/Stat/Remove/Rename/Mkdir/ReadDir |
| `sdcard` | C3, S3, S31 | SD/SDHC/SDXC card over SPI (CMD17/CMD24, CMD6 high-speed for 40 MHz); `*Card` is a `fs` Device |
| `usbhost` | S3, S31 | USB OTG host (DWC2): enumeration, HID keyboard, hub, CDC ACM, MSC/SCSI; C3 returns `ErrNotSupported` |
| `lcd` | C3, S3, S31 | SPI TFT panel driver (ST7789, ILI9341), framebuffer-free RGB565 streaming on `spi` + `gpio` |
| `camera` | S3 | LCD_CAM DVP camera capture via AHB-GDMA; other targets return `ErrUnsupported` |
| `sleep` | C3, S3, S31 | Deep/light sleep with timer/GPIO/touch/UART/WiFi/BLE wakeups (per-chip), wake cause, retention memory; C3 parks/restores the clock path across light sleep |
| `pm` | C3, S3, S31 | Reference-counted PM locks and CPU frequency scaling (C3 80/160 MHz, S3 80/160/240 MHz, S31 53/80/160/320 MHz); other targets return `ErrUnsupported` |
| `wdt` | C3, S3, S31 | Main watchdog timer (TIMG0 MWDT0) enable/feed/disable |
| `twai` | C3, S3, S31 | CAN controller (classic TWAI on C3/S3, TWAIFD in classic mode on S31); timeouts in milliseconds |
| `lpcore` | S3, S31 | LP core (ULP-RISC-V on S3, LP core on S31) image load, run, stop and wakeup sources |
| `core1` | S3, S31 | Second HP core boot and one-job work slot; hardware side only (the runtime has no core-1 worker binding yet) |
| `internal/vendortask` | C3, S3 | Stackful vendor-task runtime with per-task stacks and cooperative yield/resume; host fakes for tests |
| `internal/neterr` | all (host tests) | Shared errno naming and deadline helpers for `net`/`tls` |
| `internal/radio/semantics/*` | all (host tests) | Pure-Go OSAL, event, netif, spinlock and Wi-Fi config semantics shared by radio targets |
| `internal/ccov` | host tool | Clang source-based C coverage harnesses and `TestCScope` ownership manifest |
| `internal/regscheck` | host tool | Register-table cross-check against ESP-IDF SOC headers |
| `wakenet/wakewordpcm` | all (host test) | Generated 16 kHz wake-word PCM fixture shared by voice demos |

`wifi` provides the radio bring-up state machine, trusted hardware entropy
(C3 SAR/RNG with a fail-closed gate; S31 LP TRNG; S3 WDEV RNG), and STA association for C3,
S3 and S31. `lwip` provides the bare-metal netif/DHCP stack and registers its
hooks through the radio package; `net`, `tls`, `sntp`, and `ws` layer on that
socket ABI and the wall-clock anchor. C3, S31 and S3 have end-to-end
TCP/UDP/TLS/SNTP/WS hardware validation (S3 STA on both esp32s3 and
esp32s3-psram; its emu gate is part of dev/check_esp_dev.sh). `ota` builds on
`internal/flash` for partition/otadata and image validation and uses
`net`/`tls` for downloads; C3/S31/S3 OTA updates are hardware-validated
(S3 uses `esp32s3-psram-flash` and stages the image in PSRAM before flash
programming). Bare-metal stdlib `net` and `net/http` overlays run over the
same sockets; `_demo/esp-http-dev` verifies `http.Get` and
`http.ListenAndServe` on C3 (`esp32c3-flash-basic`, `-tags
nethttpomithttp2,wifiarena48k`), S3 (`esp32s3-psram`, `-tags
creds_local,nethttpomithttp2`) and S31 (`esp32s31-f-flash`, `-tags
creds_local,nethttpomithttp2`); S31 uses the flash DROM placement for
allow-listed read-only tables to fit the SRAM budget. S3 peripheral
hardware bring-up on the 585A board covers
GPIO, I2C scan, SPI, UART, TWAI self-test, temp, touch, PCNT, DAC, LEDC,
RMT, ADC, ULP-RISC-V, core1, PM frequency scaling, NVS, FS, light/deep
sleep and WDT status. Bluetooth is ported for C3 (NimBLE), S31
(Bluedroid BLE and classic BT profiles), and S3 (NimBLE BLE).

`sleep` and `pm` carry the register tables, the sleep flow and the policy
layer (host-testable with fake register windows). The bare-metal runtime
wires the idle light-sleep hook and monotonic clock compensation
(`llgo_baremetal_nanotime`/`llgoTimeTicksPerUs` and the S31/S3 clock-tick
hooks) so `time.Sleep` and the wall clock stay coherent across light sleep
and dynamic CPU frequency changes.
`wdt` drops the `sync.Mutex` (the bare-metal scheduler is cooperative and
the driver sequences contain no scheduling point; `sync/atomic` is
available), and `twai` takes timeout budgets in milliseconds instead of
`time.Duration`. `core1` ported the hardware side (`Ensure`, the work slot
and the C glue); its old `runtime.Core1Worker` binding has no counterpart in
this tree, so a core-1 job must not allocate or enter the scheduler.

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

The ESP quality gates are gathered in `dev/check_esp_dev.sh`:

```sh
dev/check_esp_dev.sh            # full: vet + Go/C coverage + chip-tagged tests + llgo build matrix + emu smoke
dev/check_esp_dev.sh --quick    # host vet + Go/C coverage gates only
```

- C3 target choice: `esp32c3-flash` is the ROM-direct/QEMU layout (flash offset 0x0,
  no `esp32c3flash` build tag); `pkg/esp/wifi`, `lwip`, `net` and `ble` are
  stubs there. Use `esp32c3-flash-basic` for the IDF second-stage bootloader
  app layout (flash offset 0x10000, `esp32c3flash` tag, 4 MiB flash header).
- Go coverage: `go test -cover ./pkg/esp/...` gates every package with
  statements at 90%; the same gate runs for `-tags esp32c3`,
  `-tags esp32s3` and `-tags esp32s31`.
  The touched compiler/runtime packages (`target`, `internal/dag`,
  `internal/linker`, `internal/firmware`, `internal/crosscompile`,
  `internal/runtime/overlay`, `internal/plan9asm`) get a coverage table
  only.
- C source coverage: `pkg/esp/internal/ccov` compiles small host harnesses
  with clang `-fprofile-instr-generate -fcoverage-mapping` and gates every
  measured C file on llvm-cov line coverage (90%). A harness measures the
  host-compilable slice of its target (e.g. `mmio.c`'s Xtensa/RISC-V CSR
  branch is preprocessed out on the host); owned C files without a host path
  are listed with a reason in `ccov_test.go` (`cExcluded`), and `TestCScope`
  keeps the list exhaustive. `ESP_SKIP_C_COV=1` skips the harnesses,
  `ESP_REQUIRE_C_COV=1` turns a missing clang/llvm-cov into a failure.
- Build matrix: `_demo/esp-hello-dev` and `_demo/esp-periph-dev` (a
  gpio/i2c/spi/uart smoke plus link probes for wdt/twai/lpcore/core1/fs/nvs/
  sdcard/usbhost/lcd/camera/sleep/pm)
  are built with `llgo build -force-esp-clang` for
  `esp32c3-basic`, `esp32c3-emu`, `esp32c3-flash-basic`, `esp32c3-flash`,
  `esp32s3`, `esp32s3-psram`, `esp32s31-flash` and `esp32s31-basic`. The full
  gate additionally builds the net/tls/sntp/ws, stdlib net/http
  (`esp-http-dev`), Wi-Fi STA/association/IP/coexistence, classic BT/A2DP,
  perf, opus, wakenet, audio, voice-loop, voice-net, BLE, BLE-pair,
  BLE+PM, sleep-s31, SoftAP/APSTA, ESP-NOW and C3 runtime/entropy/vtask probes
  across their targets (71 build combinations total).
- Emulator smoke: `llgo run -force-esp-clang -target=esp32c3-emu
  -emulator` on `_demo/esp-hello-dev` must print `hello esp baremetal`.
  `esp32c3-emu` is `esp32c3-basic` plus the UART0 console hook in
  `targets/device/esp/esp32c3-emu.c`.
  Set `ESP_S31_EMU_IDF_BUILD` to an existing ESP32-S31 ESP-IDF build with
  bootloader at `0x2000`, partition table at `0x8000` and factory app at
  `0x10000` to also check that main return parks without a breakpoint or a
  reboot (requires `esp-emu` 1.6.0+ and `esptool`). The check reuses the matrix
  image, or builds it separately with `--no-demos`. An unset fixture skips
  the S31 check; `--no-emu` and `--quick` skip both emulator checks.
- Real-board smoke: `dev/esp_hw_smoke.sh` builds `_demo/esp-hello-dev`
  with `-target=esp32c3-flash-basic -obin`, flashes the app image at 0x10000
  behind the IDF bootloader and asserts the serial console prints
  `hello esp baremetal` (`--port`, `--target`, `--chip`, `--offset`,
  `--timeout`, `--no-flash` to only monitor). It is optional and not part of
  `dev/check_esp_dev.sh` since it needs a board.
- Register tables: `pkg/esp/internal/regscheck` cross-checks the Go
  `*_regs_esp32*.go` constants against the ESP-IDF SOC headers (`~/esp/idf-v611`
  by default, `ESP_IDF_DIR` to override); `dev/check_esp_dev.sh` runs it and
  skips it when no IDF tree is found (`ESP_REQUIRE_REGSCHECK=1` makes that a
  failure).
