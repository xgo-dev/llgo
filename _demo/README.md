# Bare-Metal ESP32 Demos (`_demo/`)

All ESP32 demos build directly with `llgo build` (zero FreeRTOS, zero ESP-IDF project scaffolding):

```bash
# ESP32-C3 (flash / XIP)
llgo build -target esp32c3-flash -obin -o app.bin .

# ESP32-S31 (flash / XIP; BT/WiFi demos use the -f hard-float profile)
llgo build -target esp32s31-flash -goroutine-stack-size 6144 -obin -o app.bin .
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .

# ESP32-S3 (raw ROM image at flash offset 0x0)
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
# ESP32-S3 with the 8 MiB octal PSRAM heap segment
llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
```

For demos that connect to a WiFi AP, copy `creds_local.go.example` to
`creds_local.go` (gitignored) and set `wifiSSID` / `wifiPassword`.
`dev/test_esp_demos.sh` is the build matrix; `pkg/esp/README.md` covers the
packages and test gates.

## Demo index

| Demo | Target | What It Verifies |
|---|---|---|
| `_demo/esp-wifi-c3` | ESP32-C3 | Bare-metal WiFi STA + DHCP + stdlib `net` (`LookupIP`, TCP, UDP, `Listen`) |
| `_demo/esp-stdlib-c3` | ESP32-C3 | stdlib availability: json, sha256/hmac, crypto/rand, strings/io/bufio/bytes, time, sort, math/rand, regexp, flag, log, os, net; three build variants (plain, `-tags crypto`, `-tags net`) |
| `_demo/esp-softap-c3` | ESP32-C3 | WDT + SoftAP/DHCP (`192.168.4.1/24`) + AutoReconnect |
| `_demo/esp-apsta-c3` | ESP32-C3 | APSTA (SoftAP + STA), echo listener, client events, restart, concurrent dials |
| `_demo/esp-apclient-c3` | ESP32-C3 | SoftAP client paired with `esp-softap-s31` (scan, DHCP, HTTP) |
| `_demo/esp-tls-c3` | ESP32-C3 | Mbed TLS 4.1.1 HTTPS (CA + SNI/MITM check + `net.Conn`) |
| `_demo/esp-espnow-c3` | ESP32-C3 | ESP-NOW init/version/peers/broadcast/error/reinit |
| `_demo/esp-espnow-c3-peer` | ESP32-C3 | ESP-NOW broadcast ping, peer learning, unicast ack |
| `_demo/esp-ble-c3` | ESP32-C3 | NimBLE GAP scan/advertising + GATT |
| `_demo/esp-coex-c3` | ESP32-C3 | WiFi + stdlib `net` + BLE software coexistence (`libcoexist.a`) |
| `_demo/esp-nvs-c3` | ESP32-C3 | NVS v2 flash persistence across reset |
| `_demo/esp-temp-c3` | ESP32-C3 | register-level temperature sensor smoke test |
| `_demo/esp-sleep-c3` | ESP32-C3 | deep sleep + RTC timer wakeup |
| `_demo/esp-periph-c3` | ESP32-C3 | UART / SPI / LEDC / RMT / I2S / ADC probes (emu golden: `cl.TestC3PeriphGolden`) |
| `_demo/esp-http-c3` | ESP32-C3 (`-tags wifiarena48k`) | stdlib `net/http` server + client on the 48 KiB WiFi-arena C3 profile |
| `_demo/esp-fiberpool-c3` | ESP32-C3 | 12 KiB main stack + 11×6 KiB fiber pool runtime probe (recursion, >12 goroutines heap fallback, panic report) |
| `_demo/esp-bt-s31` | ESP32-S31 (`-f-flash`) | shared Bluedroid BTDM Classic SPP + BLE dual-mode (`esp-emu` + silicon) |
| `_demo/esp-bt-hfp-s31` | ESP32-S31 (`-f-flash`) | HFP Hands-Free client, call/indicator events and SCO audio path |
| `_demo/esp-bt-spp-server` | ESP32-S31 (`-f-flash`) | SPP server on SCN 1, echo loop |
| `_demo/esp-bt-spp-client` | ESP32-S31 (`-f-flash`) | SPP client battery, pattern echo and ping window |
| `_demo/esp-bt-a2dp-src` | ESP32-S31 (`-f-flash`) | A2DP source streaming a synthetic stereo tone |
| `_demo/esp-bt-a2dpsink` | ESP32-S31 (`-f-flash`) | A2DP sink + AVRCP controller, PCM ring drain |
| `_demo/esp-bt-a2dp-battery` | ESP32-S31 (`-f-flash`) | repeated A2DP session establishment battery |
| `_demo/esp-wifi-bt-coex` | ESP32-S31 (`-f-flash`) | WiFi + Classic-BT coexistence probe |
| `_demo/esp-softap-s31` | ESP32-S31 (`-f-flash`) | SoftAP (`192.168.4.1:80`) + DHCP + HTTP |
| `_demo/esp-wifi-pool-s31` | ESP32-S31 (`-f-flash`) | WiFi SRAM pool stress/watermark probe |
| `_demo/esp-espnow-s31` | ESP32-S31 (`-f-flash`) | ESP-NOW broadcast/peer probe |
| `_demo/esp-baremetal-periph` | ESP32-S31 | GPIO / I2C / UART / SPI / I2S / ADC / Touch / Temp probes |
| `_demo/esp-periph-s31` | ESP32-S31 (`-flash`) | LEDC / PCNT / RMT loopback probes |
| `_demo/esp-sleep-s31` | ESP32-S31 | PMU light/deep sleep + timer/GPIO wakeup |
| `_demo/esp-fs-s31` | ESP32-S31 | copy-on-write flash filesystem persistence |
| `_demo/esp-twai-s31` | ESP32-S31 (`-flash`) | TWAI (CAN) self-test probe |
| `_demo/esp-ota-s31` | ESP32-S31 (`-f-flash`) | OTA v1->v2 download, validation, otadata switch |
| `_demo/esp-lpcore-s31` | ESP32-S31 | LP core program load + LP wakeup of the HP core |
| `_demo/esp-init-smoke` | ESP32-S31 | package-init scheduling + var-init shape guard (emu: `TestS31InitGolden`) |
| `_demo/esp-hello-s3` | ESP32-S3 | runtime smoke: goroutines, channels, timers, recover, fmt (emu golden: `TestS3HelloGolden`) |
| `_demo/esp-periph-s3` | ESP32-S3 | GPIO / WDT / UART / I2C / SPI probes (emu golden: `TestS3PeriphGolden`) |
| `_demo/esp-wifi-s3` | ESP32-S3 (`-psram`) | WiFi STA setup/scan/connect/DHCP |
| `_demo/esp-coex-s3` | ESP32-S3 (`-psram`) | WiFi + stdlib `net` concurrent with NimBLE scan |
| `_demo/esp-wifips-s3` | ESP32-S3 (`-psram`) | WiFi modem power-save probe (NONE/MIN_MODEM/MAX_MODEM) |
| `_demo/esp-tls-s3` | ESP32-S3 (`-psram`) | Mbed TLS 4.1.1 HTTPS + X.509 CA/SNI verification |
| `_demo/esp-ble-s3` | ESP32-S3 (`-psram`) | NimBLE scan/advertising/GATT |
| `_demo/esp-net-s3` | ESP32-S3 (`-psram`) | SNTP + wallclock + WebSocket echo (`pkg/esp/ws`) |
| `_demo/esp-http-s3` | ESP32-S3 (`-psram`) | stdlib `net/http` client + server on PSRAM profile |
| `_demo/esp-chipinfo-s3` | ESP32-S3 | chip identity from eFuse + flash RDID |
| `_demo/esp-usbhost-s3` | ESP32-S3 | USB OTG host enumeration + HID keyboard |
| `_demo/esp-sdcard-s3` | ESP32-S3 | SPI SD card capacity, block round trip, `pkg/esp/fs` mount |
| `_demo/esp-dac-s3` | ESP32-S3 | RTC DAC register write/readback on GPIO17/18 |
| `_demo/esp-lcd-s3` | ESP32-S3 | ST7789 240x240 SPI display draw probe |
| `_demo/esp-camera-s3` | ESP32-S3 | DVP camera init/capture probe |
| `_demo/esp-ble-bond` | ESP32-C3 / ESP32-S31 | NVS-backed BLE peripheral bond probe (manual pair with `esp-ble-bond-central`) |
| `_demo/esp-ble-bond-central` | ESP32-C3 / ESP32-S31 | BLE central bond probe (manual pair with `esp-ble-bond`) |

`dev/test_esp_demos.sh --list` prints the build matrix. The two BLE bond
probes are manual pairing demos; all other tracked ESP demos above are in
the build matrix (the S3 PSRAM-, S31 `-f`-, and C3 `wifiarena48k`-specific
entries carry their target/tags in the matrix).
