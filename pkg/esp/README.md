# pkg/esp — Bare-Metal ESP32 Packages for llgo

Pure bare-metal Go packages for ESP32 targets — ESP32-C3 and ESP32-S31
(RISC-V: `esp32c3-flash`, `esp32s31-flash`) and ESP32-S3 (Xtensa: `esp32s3`) —
running directly on the llgo cooperative fiber runtime — **no FreeRTOS, no
ESP-IDF project scaffolding, and no external glue copy steps**. Standard
`llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .`
compiles and links everything automatically via `LLGoFiles` / `LLGoPackage`
directives.

## Wireless & Networking Architecture

All vendor binary blobs and protocol stacks are pinned to **ESP-IDF `v6.1.1`**
and linked strictly on demand (unused stacks add zero Flash/SRAM overhead):

| Package | Bare-Metal Targets | Underlying Stack | Notes |
|---|---|---|---|
| `pkg/esp/wifi` | ESP32-C3, ESP32-S3, ESP32-S31 | `pkg/esp/internal/radio` (`v6.1.1` blobs) + `pkg/esp/lwip` | STA scan/connect, DHCP, SoftAP + bare-metal DHCP server (`192.168.4.1/24`), RSSI, exponential-backoff auto-reconnect, promiscuous capture, true `libcoexist.a` software coex with BLE |
| Go stdlib `net` / `pkg/esp/net` | ESP32-C3, ESP32-S3, ESP32-S31 | `pkg/esp/lwip` (lwIP raw API) | `net.Dial`, `net.Listen`, `net.LookupHost`, `net.ListenPacket` (`TCP`/`UDP`/`DNS`) over bare-metal lwIP |
| `pkg/esp/tls` | ESP32-C3, ESP32-S3, ESP32-S31 | `pkg/esp/internal/mbedtls` (Mbed TLS 4.1.1, `v6.1.1`) | Client TLS 1.2/1.3, X.509 PEM/DER & SNI/SAN verification, certificate dates enforced once `pkg/esp/wallclock` is anchored, hardware TRNG, `DialNetConn` stdlib `net.Conn` adapter (~1.3 KiB BSS) |
| `pkg/esp/sntp` | ESP32-C3, ESP32-S3, ESP32-S31 | `pkg/esp/net` UDP | Minimal SNTPv4 client (port 123); `Sync` anchors `pkg/esp/wallclock` so TLS validates certificate validity dates |
| `pkg/esp/espnow` | ESP32-C3, ESP32-S3, ESP32-S31 | `pkg/esp/internal/radio` (`esp_now.h`) | Connectionless MAC-layer TX/RX over WiFi radio, peer table, broadcast, channel switch |
| `pkg/esp/ble` | ESP32-C3, ESP32-S3 (NimBLE)<br>ESP32-S31 (Bluedroid) | C3/S3: `pkg/esp/internal/nimble` (NimBLE)<br>S31: `pkg/esp/internal/bluedroid` (shared BTDM) | BLE GAP scan/adv + GATT client/server. Pure-BLE chips use lightweight NimBLE; dual-mode S31 shares Bluedroid with Classic BT (zero NimBLE linked) |
| `pkg/esp/bt` | ESP32-S31 | `pkg/esp/internal/bluedroid` (`libbluedroid_btdm.a`, `v6.1.1`) | Classic Bluetooth (BR/EDR) GAP + SPP server/stream; shares one BTDM controller & Bluedroid Host with `pkg/esp/ble` via refcounted lifecycle coordinator |
| `pkg/esp/ws` | All | Pure Go RFC 6455 | Client/server WebSocket over caller-supplied `net.Conn` |

## Peripherals & Other Packages

- **Bare-metal drivers implemented for all three targets** (ESP32-C3, ESP32-S3,
  ESP32-S31): `pkg/esp/gpio`, `pkg/esp/i2c`, `pkg/esp/uart`, `pkg/esp/spi`,
  `pkg/esp/i2s`, `pkg/esp/adc`, `pkg/esp/temp`, `pkg/esp/ledc`, `pkg/esp/rmt`,
  `pkg/esp/twai` (CAN), `pkg/esp/wdt` (TIMG0 MWDT0 hardware watchdog),
  `pkg/esp/sleep` (RTC/PMU light and deep sleep with timer/GPIO wakeup),
  `pkg/esp/nvs` (ESP-IDF NVS v2 flash format), `pkg/esp/fs` (copy-on-write
  flash filesystem on a data partition), `pkg/esp/sdcard` (SD/SDHC/SDXC card
  over SPI, block device + `pkg/esp/fs` Device adapter), `pkg/esp/ota` (flash
  app-slot OTA update), `pkg/esp/chipinfo` (chip model/revision, eFuse
  fields, factory MAC and flash JEDEC ID via RDID), `pkg/esp/bmperf`,
  `pkg/esp/opus`.
- **Target subsets**: `pkg/esp/pcnt` and `pkg/esp/touch` (S3 & S31; the C3 has
  no PCNT peripheral and answers `ErrUnsupported`), `pkg/esp/dac` (S3 RTC DAC
  on GPIO17/18 and S31 LP_DAC; the C3 has no DAC), `pkg/esp/lcd` (ST7789 /
  ILI9341 SPI display over `pkg/esp/spi`), `pkg/esp/camera` (S3 LCD_CAM
  DVP 8-bit capture over AHB-GDMA; the S31 path needs the AXI GDMA),
  `pkg/esp/usbhost` (DWC2
  USB OTG host: enumeration, control/bulk/interrupt transfers, HID boot
  keyboard; S3 & S31), `pkg/esp/pm`, `pkg/esp/core1`, `pkg/esp/lpcore` and
  `pkg/esp/wakenet` (S3 & S31), `pkg/esp/bt` (Classic BR/EDR + SPP; S31).
- **Shared error base**: `pkg/esp/esperr` (Go-idiomatic `errors.Is` / `errors.As`
  sentinels preserving raw ESP/lwIP codes).

## Regression check

`pkg/esp/check.sh` is the one-command regression gate for these packages:

```
 pkg/esp/check.sh            # full check
 pkg/esp/check.sh --quick    # host vet + regscheck + unit tests + C glue coverage
 pkg/esp/check.sh --no-emu   # full check, skip the emulator smoke
 pkg/esp/check.sh --no-demos # full check, skip the demo builds
```

Both modes run:

- `go vet ./pkg/esp/...`;
- the register-table cross-check `go run ./pkg/esp/internal/regscheck`: the
  hand-transcribed `*_regs_esp32<chip>.go` tables (offsets, bit positions,
  masks) are compared against the ESP-IDF `v6.1.1` SOC headers
  (`components/soc/<chip>/register/soc/*_reg.h` and `*_struct.h`), matched by
  name tokens and judged only when the header field is fully identified; any
  disagreement fails the check. It is skipped with a note when no ESP-IDF tree
  is found (`ESP_IDF_DIR`, `IDF_PATH`, `~/esp/idf-v611`, `~/esp/esp-idf`);
  `ESP_REQUIRE_REGSCHECK=1` turns that skip into a failure. Run it by hand
  with `go run ./pkg/esp/internal/regscheck [-v] [-idf DIR] [FILE...]`;
  `-v` lists the constants left for manual review;
- `go test -cover ./pkg/esp/...`, printing every package's measured coverage
  and failing when a package with tests drops below 90% (`ESP_COVER_MIN`
  overrides the gate);
- the C glue coverage gate: host harnesses in `pkg/esp/internal/cwrap` compile
  the owned glue C with clang source-based coverage, run them with stub
  hardware symbols, and require >= 90% line coverage per file; every other
  owned C file is listed as excluded with a reason in
  `internal/cwrap/manifest.go`. See `pkg/esp/internal/cwrap/README.md` for the
  harness list, exclusion categories and how to add a harness (requires a
  clang/llvm-profdata/llvm-cov toolchain on `PATH`, e.g. Homebrew LLVM;
  `ESP_SKIP_C_COV=1` skips the C gate, and `ESP_REQUIRE_C_COV=1` - which
  check.sh sets for this step - makes a missing toolchain fail instead of
  skip).

The full mode additionally runs:

- the chip-tagged host tests: `-tags esp32s31` over `./pkg/esp/...`
  (coverage table printed for reference, not gated because some chip-tagged
  register helpers are only called by the baremetal backends), `-tags esp32s3`
  over the S3-ported package list and `-tags esp32c3` over `./pkg/esp/...`
  (both coverage-gated at the same threshold);
- baremetal profile type-checks (`go build -tags "llgo baremetal esp32s31"`,
  `"llgo baremetal esp32c3 esp32c3flash"` and `"llgo baremetal esp32s3"`);
- the demo cross-target build smoke through `dev/test_esp_demos.sh`
  (`esp-baremetal-periph esp-bt-s31 esp-wifi-c3 esp-periph-c3 esp-periph-s31
  esp-sleep-s31 esp-fs-s31 esp-ota-s31 esp-twai-s31 esp-hello-s3
  esp-usbhost-s3 esp-coex-s3 esp-wifips-s3 esp-chipinfo-s3`);
- the esp-emu smoke when `esp-emu` is installed: the golden demos
  (`TestS31InitSmokeGolden`, `TestC3PeriphGolden`, `TestS3HelloGolden`,
  `TestS3PeriphGolden`) plus the early-panic and stack-guard suites. A
  skipped test fails the smoke (nothing should skip once the emulator is
  found), and `ESP_REQUIRE_EMU=1` turns a missing emulator into a failure.

`LLGO_BIN` (or `LLGO_TEST_COMPILER`) names the llgo compiler for the demo
builds; when unset one is built from the tree into `${TMPDIR:-/tmp}/llgo-esp-check`.
`ESP_CHECK_DEMOS` overrides the demo list, `ESP_EMU` the emulator path, and
`--no-demos` / `--no-emu` skip the matching step. esp-emu instances cannot
run concurrently, so do not run the emulator smoke next to another emulator
session.

## Package Layout

```
pkg/esp/<name>/
├── <name>.go                    Public Go API (no build tags)
├── <name>_baremetal.go          //go:build llgo && baremetal (and chip tags where needed)
├── <name>_baremetal_<chip>.go   Target-specific LLGoFiles / LLGoPackage wiring
├── <name>_regs_esp32<chip>.go   Register table transcribed from the IDF SOC headers
│                                (//go:build <chip>), checked by internal/regscheck
├── _wrap/                       Thin C adapter compiled automatically by llgo
└── <name>_stub.go               Host / unsupported-chip stubs returning errUnsupported
```

## Internal Runtime & Blob Packages

- `pkg/esp/internal/blobs/esp32c3`: ESP-IDF `v6.1.1` ESP32-C3 WiFi/PHY/Coex/BT blobs + `MANIFEST.sha256`.
- `pkg/esp/internal/blobs/esp32s31`: ESP-IDF `v6.1.1` ESP32-S31 BTDM blobs + prebuilt `libbluedroid_btdm.a` + reproducible `//go:generate` build script (`build-bluedroid-v611.sh`) + `llgo_bluedroid_cfg_hash` link-time guard.
- `pkg/esp/internal/radio`: Bare-metal WiFi/Coex framework for ESP32-C3, ESP32-S3 and ESP32-S31. Shared semantics live in `semantics/` (OSAL contracts, event post, WiFi config/event decoding, netif gating); per-target adapters keep the chip-specific OSAL/ISR/RF glue.
- `pkg/esp/internal/nimble`: Bare-metal NimBLE NPL & BTDM VHCI bridge for ESP32-C3 and ESP32-S3.
- `pkg/esp/internal/bluedroid`: Shared bare-metal BTDM/Bluedroid OSAL & refcounted lifecycle coordinator for ESP32-S31.
- `pkg/esp/internal/regscheck`: Register-table cross-check tool (Go tables vs ESP-IDF SOC headers), run by `check.sh`.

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
- `_demo/esp-sdcard-s3`: ESP32-S3 SD card over SPI (capacity, block round trip, `pkg/esp/fs` mount)
- `_demo/esp-coex-s3`: ESP32-S3 WiFi STA + stdlib `net` traffic concurrent with NimBLE BLE scan (`libcoexist.a`)
- `_demo/esp-chipinfo-s3`: ESP32-S3 chip identity from eFuse + flash RDID (model, revision, package, MAC, JEDEC ID)
- `_demo/esp-wifips-s3`: ESP32-S3 WiFi station modem power-save probe (NONE/MIN_MODEM/MAX_MODEM latency, readback, scan/light-sleep interaction)
- `_demo/esp-hello-s3`: ESP32-S3 bare-metal runtime smoke (goroutines, channels, prints)
- `_demo/esp-dac-s3`: ESP32-S3 RTC DAC register readback on GPIO17/18
- `_demo/esp-lcd-s3`: ESP32-S3 ST7789 SPI display draw probe
- `_demo/esp-camera-s3`: ESP32-S3 DVP camera init/timeout probe
- `_demo/esp-periph-s3`: ESP32-S3 register-level GPIO / WDT / UART / I2C / SPI probes (emu golden: `cl.TestS3PeriphGolden`)
- `_demo/esp-wifi-s3`: ESP32-S3 WiFi STA setup, scan, connect and DHCP
- `_demo/esp-ble-s3`: ESP32-S3 NimBLE scan, advertising and GATT peripheral
- `_demo/esp-net-s3`: ESP32-S3 network-layer (net/lwIP) probe
- `_demo/esp-tls-s3`: ESP32-S3 Mbed TLS + X.509 CA verification probe
- `_demo/esp-sleep-c3`: ESP32-C3 deep sleep + RTC timer wakeup
- `_demo/esp-temp-c3`: ESP32-C3 register-level temperature sensor smoke test
- `_demo/esp-espnow-s31`: ESP32-S31 ESP-NOW probe (unassociated WiFi driver)
- `_demo/esp-espnow-c3-peer`: ESP32-C3 ESP-NOW peer probe
- `_demo/esp-softap-s31`: ESP32-S31 SoftAP + HTTP probe
- `_demo/esp-apclient-c3`: ESP32-C3 SoftAP client probe (associates with the S31's SoftAP)
- `_demo/esp-lpcore-s31`: ESP32-S31 LP-core program load + LP-core wakeup
- `_demo/esp-ota-s31`: ESP32-S31 OTA update demo
- `_demo/esp-wifi-bt-coex`: ESP32-S31 WiFi + Classic-BT coexistence probe
- `_demo/esp-ble-bond` / `_demo/esp-ble-bond-central`: NVS-backed BLE bonding probes (peripheral + central pair)
- `_demo/esp-bt-spp-server` / `_demo/esp-bt-spp-client`: ESP32-S31 SPP server (SCN 1 echo) and client
- `_demo/esp-bt-a2dp-src` / `_demo/esp-bt-a2dp-battery`: ESP32-S31 A2DP source stream and link-establishment battery
- `_demo/esp-init-smoke`: package-init scheduling + var-init shape guard (emu: `TestS31InitSmokeGolden`)
