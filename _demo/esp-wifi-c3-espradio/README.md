# esp-wifi-c3-espradio

Bare-metal (no FreeRTOS, no ESP-IDF project) ESP32-C3 WiFi + lwIP 2.2.0 firmware
driving the official `pkg/esp/wifi` and `pkg/esp/net` packages on `llgo -target esp32c3-flash`.

## Architecture

- **`radio/`**: Clean `espradio` C/Go OSAL + WiFi driver glue on top of llgo's cooperative fiber
  scheduler, exporting the `llgo_wifi_*` C ABI (v2) consumed by `pkg/esp/wifi/wifi_baremetal.go`.
  Includes built-in L2 DHCP client (`radio/dhcp.go`) triggered on `WIFI_EVENT_STA_CONNECTED`.
- **`lwipport/`**: Bare-metal lwIP 2.2.0 OS-mode port (`sys_arch.c`, `netif_wifi.c`, `net_glue.c`),
  exporting the `llgo_net_*` C ABI consumed by `pkg/esp/net/net_baremetal.go` and registering its
  netif hooks into `radio` via `init()`.
- **`main.go`**: Pure `pkg/esp/wifi` + `pkg/esp/net` application code exercising W1–W5:
  `wifi.Setup` → `wifi.Start` → `wifi.Scan` → `wifi.SetSTA` + `wifi.Connect` + `EvGotIP` →
  `net.Resolve` (public DNS) → `net.Dial` (real HTTP GET).

## SRAM Layout (`targets/esp32c3-flash.memory.ld`, 384 KiB, zero overlap)

| Region | Address Range | Size | Contents |
|---|---|---|---|
| SRAM1 | `0x3FC80000..0x3FCB8000` | 224 KiB | `.data` (~7.6K) + `.bss` (~48.7K) + `.wifiarena` (64K) + Go GC Heap (~104K free) |
| WIFI_IRAM | `0x3FCB8000..0x3FCC6000` | 56 KiB | `.wifiiram` (~36.1K, IRAM view `0x403B8000..0x403C6000`) |
| STACK | `0x3FCC6000..0x3FCCA000` | 16 KiB | Main `.stack` |
| EXC_SAFE | `0x3FCCA000..0x3FCCA100` | 256 B | Trap scratch area |
| FIBER_POOL | `0x3FCCA100..0x3FCDE000` | 79.75 KiB | 6 × 12 KiB fiber stack slots (below ROM `ets_intr_lock` @ `0x3fcde710`) |
| ROM_BAND | `0x3FCDF800..0x3FCE0000` | 2 KiB | ROM WiFi/BLE pointer slots (excluded from GC roots) |

## Prerequisites & Build

1. Extract the ESP32-C3 WiFi/PHY/Coex blobs, headers, and ROM ld scripts pinned to
   the stable **ESP-IDF v6.1.1** release tag (with `libwpa_supplicant.a` and
   `libregulatory.a` in `idfparts/lib/`):
   ```bash
   ./extract-idf-v611.sh
   ```
2. Copy `creds_local.go.example` to `creds_local.go` (gitignored) and fill in your AP credentials.
3. Build (auto-extracts lwIP 2.2.0 from `$IDF_PATH` if `lwip/` is absent):
   ```bash
   ./build.sh
   ```
4. Flash to ESP32-C3:
   ```bash
   esptool --chip esp32c3 -p /dev/cu.usbmodem1201 --baud 921600 --after hard-reset write-flash 0x10000 wifi.bin.bin
   ```

## Hardware Verification (ESP32-C3 rev0.4)

5/5 consecutive cold-boot runs PASS (~9.0–9.5 s each):
- W1/W2: `wifi.Setup()` + `wifi.Start()`, MAC read OK
- W3: `wifi.Scan()` returns 13–14 live APs
- W4: WPA2-PSK association + DHCP lease (`EvGotIP`), zero retries
- W5: `net.Resolve("www.baidu.com")` + `net.Dial(..., 80, ...)` → `HTTP/1.0 200 OK` (`err=0, drop=0/0`)
