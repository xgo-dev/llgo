# esp-wifi-c3

Zero-script bare-metal ESP32-C3 WiFi + lwIP 2.2.0 demo using the official
`pkg/esp/wifi` and `pkg/esp/net` packages (no FreeRTOS, no ESP-IDF project,
no `build.sh`).

## Build & Flash

1. Copy `creds_local.go.example` to `creds_local.go` (gitignored) and fill in your AP credentials.
2. Build directly with `llgo`:
   ```bash
   llgo build -target esp32c3-flash -obin -o app.bin .
   ```
3. Flash to ESP32-C3:
   ```bash
   esptool --chip esp32c3 -p /dev/cu.usbmodem1201 --baud 921600 --after hard-reset write-flash 0x10000 app.bin.bin
   ```

## Verified Hardware Results (ESP32-C3 rev0.4, ESP-IDF v6.1.1 blobs)

- **5/5** consecutive cold-boot runs PASS (~8.6–14.7 s): `wifi.Setup` → `wifi.Start` →
  `wifi.Scan` (13–14 APs) → `wifi.SetSTA` + `wifi.Connect` + native lwIP DHCP (`EvGotIP`) →
  `net.Resolve` (public DNS) → `net.Dial` HTTP GET (`HTTP/1.0 200 OK`, `err=0, drop=0/0`).
- **SRAM ledger (384 KiB total)**:
  - `.data` 7.5 KiB + `.bss` 36.9 KiB + `.wifiarena` 64 KiB → **~115.5 KiB free Go GC Heap**
  - `.wifiiram` 34.0 KiB / 56 KiB
  - `_fiber_stack_pool` 72 KiB / 79.75 KiB (7 slots: 4×8K + 2×12K + 1×16K; 0 B taken from GC heap)
