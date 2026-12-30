# pkg/esp — Bare-Metal ESP32 Packages for llgo

Pure bare-metal Go packages for ESP32 RISC-V targets (`esp32c3-flash`,
`esp32s31-flash`) running directly on the llgo cooperative fiber runtime —
**no FreeRTOS, no ESP-IDF project scaffolding, and no external glue copy steps**.
Standard `llgo build -target esp32c3-flash -obin -o app.bin .` compiles and
links everything automatically via `LLGoFiles` / `LLGoPackage` directives.

## Wireless & Networking Architecture

All vendor binary blobs and protocol stacks are pinned to **ESP-IDF `v6.1.1`**
and linked strictly on demand (unused stacks add zero Flash/SRAM overhead):

| Package | Bare-Metal Targets | Underlying Stack | Notes |
|---|---|---|---|
| `pkg/esp/wifi` | ESP32-C3, ESP32-S3, ESP32-S31 | `pkg/esp/internal/radio` (`v6.1.1` blobs) + `pkg/esp/lwip` | STA scan/connect, DHCP, SoftAP + bare-metal DHCP server (`192.168.4.1/24`), RSSI, exponential-backoff auto-reconnect, true `libcoexist.a` software coex with BLE |
| Go stdlib `net` / `pkg/esp/net` | ESP32-C3, ESP32-S3, ESP32-S31 | `pkg/esp/lwip` (lwIP raw API) | `net.Dial`, `net.Listen`, `net.LookupHost`, `net.ListenPacket` (`TCP`/`UDP`/`DNS`) over bare-metal lwIP |
| `pkg/esp/tls` | ESP32-C3, ESP32-S31 | `pkg/esp/internal/mbedtls` (Mbed TLS 4.1.1, `v6.1.1`) | Client TLS 1.2/1.3, X.509 PEM/DER & SNI/SAN verification, certificate dates enforced once `pkg/esp/wallclock` is anchored, hardware TRNG, `DialNetConn` stdlib `net.Conn` adapter (~1.3 KiB BSS) |
| `pkg/esp/sntp` | ESP32-C3, ESP32-S31 | `pkg/esp/net` UDP | Minimal SNTPv4 client (port 123); `Sync` anchors `pkg/esp/wallclock` so TLS validates certificate validity dates |
| `pkg/esp/espnow` | ESP32-C3, ESP32-S31 | `pkg/esp/internal/radio` (`esp_now.h`) | Connectionless MAC-layer TX/RX over WiFi radio, peer table, broadcast, channel switch |
| `pkg/esp/ble` | ESP32-C3, ESP32-S3 (NimBLE)<br>ESP32-S31 (Bluedroid) | C3/S3: `pkg/esp/internal/nimble` (NimBLE)<br>S31: `pkg/esp/internal/bluedroid` (shared BTDM) | BLE GAP scan/adv + GATT client/server. Pure-BLE chips use lightweight NimBLE; dual-mode S31 shares Bluedroid with Classic BT (zero NimBLE linked) |
| `pkg/esp/bt` | ESP32-S31 | `pkg/esp/internal/bluedroid` (`libbluedroid_btdm.a`, `v6.1.1`) | Classic Bluetooth (BR/EDR) GAP + SPP server/stream; shares one BTDM controller & Bluedroid Host with `pkg/esp/ble` via refcounted lifecycle coordinator |
| `pkg/esp/ws` | All | Pure Go RFC 6455 | Client/server WebSocket over caller-supplied `net.Conn` |

## Peripherals & Other Packages

- **Bare-metal MMIO, reliability & storage drivers implemented**: `pkg/esp/nvs` (ESP-IDF NVS v2 flash format, C3 & S31), `pkg/esp/fs` (copy-on-write flash filesystem on a data partition, all targets), `pkg/esp/wdt` (TIMG0 MWDT0 hardware watchdog, C3 & S31), `pkg/esp/gpio`, `pkg/esp/i2c`,
  `pkg/esp/uart`, `pkg/esp/spi`, `pkg/esp/i2s`, `pkg/esp/adc`, `pkg/esp/temp`,
  `pkg/esp/touch`, `pkg/esp/ledc`, `pkg/esp/pcnt` (S3 & S31; the C3 has no
  PCNT peripheral and answers `ErrUnsupported`), `pkg/esp/rmt`
  (uart, spi, i2s, adc, ledc and rmt cover C3, S3 and S31),
  `pkg/esp/usbhost` (DWC2 USB OTG host: enumeration, control/bulk/interrupt
  transfers, HID boot keyboard; S3 & S31),
  `pkg/esp/sleep` (PMU deep/light sleep + timer/GPIO wakeup, S31), `pkg/esp/bmperf`,
  `pkg/esp/chipinfo` (chip model/revision, eFuse fields, factory MAC and flash JEDEC ID via RDID).
- **Shared error base**: `pkg/esp/esperr` (Go-idiomatic `errors.Is` / `errors.As`
  sentinels preserving raw ESP/lwIP codes).

## Regression check

`pkg/esp/check.sh` is the one-command regression gate for these packages:

```
 pkg/esp/check.sh            # full check (~30 s warm)
 pkg/esp/check.sh --quick    # go vet + host unit tests with the coverage gate
```

`--quick` runs `go vet ./pkg/esp/...` and `go test -cover ./pkg/esp/...`, prints
every package's measured coverage and fails when a package with tests drops
below 90% (`ESP_COVER_MIN` overrides the gate). It also runs the C glue
coverage gate: host harnesses in `pkg/esp/internal/cwrap` compile the owned
glue C with clang source-based coverage, run them with stub hardware symbols,
and require >= 90% line coverage per file; every other owned C file is listed
as excluded with a reason in `internal/cwrap/manifest.go`. See
`pkg/esp/internal/cwrap/README.md` for the harness list, exclusion categories
and how to add a harness (requires a clang/llvm-profdata/llvm-cov toolchain on
`PATH`, e.g. Homebrew LLVM; `ESP_SKIP_C_COV=1` skips the C gate, and
`ESP_REQUIRE_C_COV=1` - which check.sh sets for this step - makes a missing
toolchain fail instead of skip).

The full mode additionally runs `go test -tags esp32s31 ./pkg/esp/...` (the
chip-tagged host tests; its coverage table is printed for reference because
some peripheral packages still carry chip-tagged register helpers that only
the baremetal backends call), type-checks both baremetal profiles
(`go build -tags "llgo baremetal esp32s31"` and the esp32c3 profile), builds a
few demos across targets through `dev/test_esp_demos.sh` and runs the
esp-emu smoke when `esp-emu` is installed: the golden demos
(`TestS31InitSmokeGolden`, `TestC3PeriphGolden`, `TestS3HelloGolden`,
`TestS3PeriphGolden`) plus the early-panic and stack-guard suites. A skipped
test fails the smoke (nothing should skip once the emulator is found), and
`ESP_REQUIRE_EMU=1` turns a missing emulator into a failure.

`LLGO_BIN` (or `LLGO_TEST_COMPILER`) names the llgo compiler for the demo
builds; when unset one is built from the tree into `${TMPDIR:-/tmp}/llgo-esp-check`.
`ESP_CHECK_DEMOS` overrides the demo list, `ESP_EMU` the emulator path, and
`--no-demos` / `--no-emu` skip the matching step. esp-emu instances cannot
run concurrently, so do not run the emulator smoke next to another emulator
session.

## Package Layout

```
pkg/esp/<name>/
├── <name>.go                 Public Go API (no build tags)
├── <name>_baremetal.go       //go:build llgo && baremetal (and chip tags where needed)
├── <name>_baremetal_<chip>.go  Target-specific LLGoFiles / LLGoPackage wiring
├── _wrap/                    Thin C adapter compiled automatically by llgo
└── <name>_stub.go            Host / unsupported-chip stubs returning errUnsupported
```

## Internal Runtime & Blob Packages

- `pkg/esp/internal/blobs/esp32c3`: ESP-IDF `v6.1.1` ESP32-C3 WiFi/PHY/Coex/BT blobs + `MANIFEST.sha256`.
- `pkg/esp/internal/blobs/esp32s31`: ESP-IDF `v6.1.1` ESP32-S31 BTDM blobs + prebuilt `libbluedroid_btdm.a` + reproducible `//go:generate` build script (`build-bluedroid-v611.sh`) + `llgo_bluedroid_cfg_hash` link-time guard.
- `pkg/esp/internal/radio`: Bare-metal WiFi/Coex OSAL & ISR framework for ESP32-C3.
- `pkg/esp/internal/nimble`: Bare-metal NimBLE NPL & BTDM VHCI bridge for ESP32-C3.
- `pkg/esp/internal/bluedroid`: Shared bare-metal BTDM/Bluedroid OSAL & refcounted lifecycle coordinator for ESP32-S31.

## Demos

- `_demo/esp-wifi-c3`: ESP32-C3 WiFi STA + DHCP + Go stdlib `net` (DNS/TCP/UDP)
- `_demo/esp-espnow-c3`: ESP32-C3 bare-metal ESP-NOW
- `_demo/esp-ble-c3`: ESP32-C3 bare-metal BLE (NimBLE scan + GATT + advertising)
- `_demo/esp-coex-c3`: ESP32-C3 WiFi + BLE software coexistence (`libcoexist.a`)
- `_demo/esp-nvs-c3`: ESP32-C3 bare-metal NVS v2 flash persistence
- `_demo/esp-periph-c3`: ESP32-C3 UART / SPI / LEDC / RMT / I2S / ADC register-level smoke test (emu golden: `cl.TestC3PeriphGolden`)
- `_demo/esp-tls-c3`: ESP32-C3 bare-metal Mbed TLS 4.1.1 HTTPS (X.509 CA + MITM check + `net.Conn`)
- `_demo/esp-softap-c3`: ESP32-C3 bare-metal hardware WDT + SoftAP/DHCP Server + AutoReconnect probe
- `_demo/esp-bt-s31`: ESP32-S31 shared Bluedroid BTDM Classic SPP + BLE dual-mode (`esp-emu` + `bumble_spp_peer.py`)
- `_demo/esp-baremetal-periph`: Bare-metal peripheral probes
- `_demo/esp-periph-s31`: ESP32-S31 LEDC PWM + PCNT pulse counter + RMT TX/RX loopback smoke test
- `_demo/esp-sleep-s31`: ESP32-S31 PMU light sleep + deep sleep timer/GPIO wakeup loop
- `_demo/esp-fs-s31`: ESP32-S31 flash filesystem persistence across resets (write, large file, rename/remove, remount verify)
- `_demo/esp-twai-s31`: ESP32-S31 TWAI (CAN) self-test probe (std/ext frames, bitrates, filter, listen-only)
- `_demo/esp-usbhost-s3`: ESP32-S3 USB OTG host enumeration + HID keyboard reports
- `_demo/esp-coex-s3`: ESP32-S3 WiFi STA + stdlib `net` traffic concurrent with NimBLE BLE scan (`libcoexist.a`)
- `_demo/esp-chipinfo-s3`: ESP32-S3 chip identity from eFuse + flash RDID (model, revision, package, MAC, JEDEC ID)
- `_demo/esp-wifips-s3`: ESP32-S3 WiFi station modem power-save probe (NONE/MIN_MODEM/MAX_MODEM latency, readback, scan/light-sleep interaction)
