# esp-wifi-c3

Zero-script bare-metal ESP32-C3 WiFi + Go standard library `net` demo
(ESP-IDF v6.1.1 blobs + lwIP 2.2.0 + native DHCP, no FreeRTOS, no `build.sh`).

## Build & Flash

1. Copy `creds_local.go.example` to `creds_local.go` (gitignored) and fill in your AP credentials.
2. Build directly with `llgo`:
   ```bash
   llgo build -target esp32c3-flash -obin -o app .
   ```
3. Flash to ESP32-C3:
   ```bash
   esptool --chip esp32c3 -p <PORT> --baud 921600 --after hard-reset write-flash 0x10000 app.bin
   ```

## Verified Hardware Results (ESP32-C3 rev0.4, ESP-IDF v6.1.1 blobs)

- **3/3** consecutive cold-boot runs PASS (8.7–9.1 s):
  - `wifi.Setup` → `wifi.Start` → `wifi.Scan` (13–14 live APs) → `wifi.SetSTA` + `wifi.Connect` + native lwIP DHCP (`EvGotIP`)
  - `net.LookupIP("www.baidu.com")` (public DNS via lwIP)
  - `net.DialTimeout("tcp", "www.baidu.com:80", 10*time.Second)` → `HTTP/1.0 200 OK`
  - `net.ListenPacket("udp4", "127.0.0.1:18089")` UDP echo
  - `net.Listen("tcp4", "127.0.0.1:18088")` + `Accept` + `DialTimeout` TCP loopback echo
  - `NETIF stats`: `err=0, drop=0/0`
- **SRAM ledger (384 KiB total, with full stdlib `net`)**:
  - `.data` 14.3 KiB + `.bss` 40.8 KiB + `.wifiarena` 64 KiB → **~105 KiB free Go GC Heap** (only +10.6 KiB SRAM overhead vs `pkg/esp/net`)
  - `.wifiiram` 34.0 KiB / 56 KiB
  - `_fiber_stack_pool` 72 KiB / 79.75 KiB (7 slots: 4×8K + 2×12K + 1×16K; 0 B taken from GC heap)
- **Note on `net/http` on ESP32-C3**: Go stdlib `net/http` pulls in `crypto/tls`, `crypto/x509`, and HTTP/2 tables (~335 KiB `.data`), exceeding C3's 384 KiB internal SRAM. On C3, use stdlib `net` with a lightweight HTTP/MQTT/WS client. The same applies to the ESP32-S3 even with the `esp32s3-psram` target: PSRAM only backs the GC heap, while `net/http`'s static `.data`+`.bss` is ~620 KiB against 416 KiB SRAM (216 KiB over). See `artifacts/stdlib-support.md` / `artifacts/stdlib-http-s3.md`.
