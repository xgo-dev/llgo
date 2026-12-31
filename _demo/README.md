# Bare-Metal ESP32 Demos (`_demo/`)

All ESP32 demos build directly with `llgo build` (zero FreeRTOS, zero ESP-IDF project scaffolding):

```bash
# ESP32-C3 (flash / XIP)
llgo build -target esp32c3-flash -obin -o app .

# ESP32-S31 (flash / XIP)
llgo build -target esp32s31-flash -goroutine-stack-size 6144 -obin -o app .

# ESP32-S3 (raw ROM image at flash offset 0x0)
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app .
# ESP32-S3 with the 8 MiB octal PSRAM heap segment
llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app .
```

| Demo | Target | What It Verifies |
|---|---|---|
| `_demo/esp-wifi-c3` | ESP32-C3 | Bare-metal WiFi STA + DHCP + Go stdlib `net` (`LookupIP`, TCP, UDP, `net.Listen`) |
| `_demo/esp-stdlib-c3` | ESP32-C3 | Go stdlib availability: json, sha256/hmac, crypto/rand, strings/io/bufio/bytes, time, sort, math/rand, regexp, flag, log, os, stdlib `net` (three build variants; `net/http`/`crypto/tls` do not fit C3 SRAM) |
| `_demo/esp-softap-c3` | ESP32-C3 | Hardware WDT (`pkg/esp/wdt`) + SoftAP/DHCP Server (`192.168.4.1/24`) + WiFi AutoReconnect |
| `_demo/esp-tls-c3` | ESP32-C3 | Bare-metal Mbed TLS 4.1.1 HTTPS (X.509 CA + SNI/MITM check + `net.Conn` adapter) |
| `_demo/esp-espnow-c3` | ESP32-C3 | Bare-metal ESP-NOW broadcast/peer TX & RX over WiFi radio |
| `_demo/esp-ble-c3` | ESP32-C3 | Bare-metal BLE (NimBLE GAP scan/advertising + GATT) |
| `_demo/esp-coex-c3` | ESP32-C3 | ESP32-C3 WiFi + BLE software coexistence (`libcoexist.a`) |
| `_demo/esp-nvs-c3` | ESP32-C3 | Pure bare-metal ESP-IDF NVS v2 flash persistence across reset |
| `_demo/esp-periph-c3` | ESP32-C3 | Bare-metal UART / SPI / LEDC / RMT / I2S / ADC register probes (emu golden: `cl.TestC3PeriphGolden`) |
| `_demo/esp-bt-s31` | ESP32-S31 | Shared Bluedroid BTDM Classic SPP + BLE dual-mode (`esp-emu` + `bumble_spp_peer.py`) |
| `_demo/esp-baremetal-periph` | ESP32-S31 | Bare-metal MMIO peripheral probes (GPIO, I2C, UART, SPI, I2S, ADC, Temp, Touch) |
| `_demo/esp-init-smoke` | ESP32-S31 | Package-init scheduling + var-init shape guard (golden-compared PASS lines; hosted mirror in `test/pkginit_test.go`) |
| `_demo/diagnostics/sram-baseline` | ESP32-S31 | Bare-metal SRAM runtime & GC baseline probe (bring-up diagnostics) |
| `_demo/esp-hello-s3` | ESP32-S3 | Bare-metal runtime smoke: goroutines, channels, timers, recover, `fmt` (emu golden: `cl.TestS3HelloGolden`) |
| `_demo/esp-periph-s3` | ESP32-S3 | Bare-metal GPIO / WDT / UART / I2C / SPI register probes (emu golden: `cl.TestS3PeriphGolden`) |
| `_demo/esp-wifi-s3` | ESP32-S3 | Bare-metal WiFi STA (setup, scan, connect, DHCP) |
| `_demo/esp-tls-s3` | ESP32-S3 | Bare-metal Mbed TLS 4.1.1 HTTPS (X.509 CA, SNI/SAN, `net.Conn`) |
| `_demo/esp-ble-s3` | ESP32-S3 | Bare-metal BLE (NimBLE GAP scan/advertising, GATT) |
| `_demo/esp-net-s3` | ESP32-S3 | WiFi STA + SNTP -> `pkg/esp/wallclock` + WebSocket echo (`pkg/esp/ws`) |
| `_demo/esp-http-s3` | ESP32-S3 | stdlib `net/http` client + server on the PSRAM profile |
| `_demo/esp-http-c3` | ESP32-C3 | stdlib `net/http` client + server on the flash (XIP) profile (1 KiB transport buffers + no gzip; `-tags wifiarena48k`) |
| `_demo/esp-chipinfo-s3` | ESP32-S3 | Chip identity from eFuse + flash RDID: model, wafer revision, package, base MAC, JEDEC ID |

For demos that connect to a WiFi AP, copy `creds_local.go.example` to `creds_local.go` (gitignored) and set `wifiSSID` / `wifiPassword`.
