# ESP bare-metal demos

Board and emulator probes for the `pkg/esp` packages. Unless noted, build
with `LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target <target> ...`.
Each demo directory has its own README with the exact build, flash and
expected-marker instructions. Credentials, when needed, come from a
gitignored `creds_local.go`; nothing in this tree contains real credentials.

## Boot, runtime and toolchain

| Demo | Purpose | Primary targets |
|---|---|---|
| [`esp-hello-dev`](esp-hello-dev/README.md) | Console hello / boot smoke | 8 targets in the build matrix |
| [`esp-callback-c3`](esp-callback-c3/README.md) | C→Go callback step semantics | `esp32c3-emu` |
| [`esp-gc-root-probe`](esp-gc-root-probe/README.md) | Conservative GC root scan probe | `esp32c3-emu` |
| [`esp-runtime-c3`](esp-runtime-c3/README.md) | Runtime scheduling/layout regression | `esp32c3-flash-basic` |
| [`esp-perf-dev`](esp-perf-dev/README.md) | Cycle/benchmark and memory probe | C3/S3/S31 |
| [`esp-vtask-c3`](esp-vtask-c3/README.md) | Stackful vendor-task scheduling | `esp32c3-flash-basic` |
| [`esp-vtask-isr-c3`](esp-vtask-isr-c3/README.md) | Vendor-task ISR yield guard | `esp32c3-flash-basic` |
| [`esp-sleep-s31`](esp-sleep-s31/README.md) | Sleep/wake and goroutine regression | `esp32s31-flash` |
| [`esp-psram-s31`](esp-psram-s31/README.md) | S31 PSRAM 200 MHz bandwidth and DFS/light-sleep speed-sync probe | `esp32s31-f-flash` |

## Wi-Fi, network and entropy

| Demo | Purpose | Primary targets |
|---|---|---|
| [`esp-wifi-dev`](esp-wifi-dev/README.md) | `wifi.Setup` link/bring-up probe | `esp32c3-flash-basic` |
| [`esp-wifi-assoc-c3`](esp-wifi-assoc-c3/README.md) | STA association (no DHCP) | `esp32c3-flash-basic` |
| [`esp-wifi-ip-c3`](esp-wifi-ip-c3/README.md) | STA + DHCP IP | `esp32c3-flash-basic` |
| [`esp-wifi-s31`](esp-wifi-s31/README.md) | S31 STA scan/assoc/DHCP | `esp32s31-f-flash` |
| [`esp-wifi-pm-s31`](esp-wifi-pm-s31/README.md) | S31 Wi-Fi modem sleep + automatic light sleep | `esp32s31-f-flash` |
| [`esp-softap-c3`](esp-softap-c3/README.md) | C3 SoftAP / APSTA / WPA2 | `esp32c3-flash-basic` |
| [`esp-softap-s3`](esp-softap-s3/README.md) | S3 SoftAP / APSTA / WPA2 | `esp32s3` |
| [`esp-softap-s31`](esp-softap-s31/README.md) | S31 SoftAP | `esp32s31-f-flash` |
| [`esp-net-c3`](esp-net-c3/README.md) | TCP/UDP/SNTP/TLS/WS probe | `esp32c3-flash-basic` |
| [`esp-net-s3`](esp-net-s3/README.md) | S3 network + emu Wi-Fi gate | `esp32s3`, `esp32s3-psram` |
| [`esp-net-s31`](esp-net-s31/README.md) | S31 STA + TCP/UDP/SNTP/TLS/WS | `esp32s31-f-flash` |
| [`esp-http-dev`](esp-http-dev/README.md) | stdlib `net`/`net/http` server + client smoke | `esp32c3-flash-basic`, `esp32s3-psram`, `esp32s31-f-flash` |
| [`esp-tls-c3`](esp-tls-c3/README.md) | TLS client probe | `esp32c3-flash-basic` |
| [`esp-tls-dev`](esp-tls-dev/README.md) | TLS link probe | C3 flash-basic, S31 f-flash |
| [`esp-sntp-c3`](esp-sntp-c3/README.md) | SNTP + wall clock | `esp32c3-flash-basic` |
| [`esp-ws-c3`](esp-ws-c3/README.md) | WebSocket client probe | `esp32c3-flash-basic` |
| [`esp-entropy-c3`](esp-entropy-c3/README.md) | SAR/entropy ownership and quality | `esp32c3-flash-basic` |
| [`esp-rand-c3`](esp-rand-c3/README.md) | `crypto/rand` trusted-provider path | `esp32c3-flash-basic` |
| [`esp-rand-fail-c3`](esp-rand-fail-c3/README.md) | `crypto/rand` fail-closed control | `esp32c3-flash-basic` |
| [`espnow-probe`](espnow-probe/README.md) | ESP-NOW two-board exchange | C3, S31 |

## Bluetooth, audio and peripherals

| Demo | Purpose | Primary targets |
|---|---|---|
| [`esp-ble-pair`](esp-ble-pair/README.md) | BLE GATT periph/central + pairing/bond | C3, S3, S31 (S31 uses radio target) |
| [`esp-ble-s3`](esp-ble-s3/README.md) | S3 BLE scan/advertise | `esp32s3`, `esp32s3-psram` |
| [`esp-ble-pm-s3`](esp-ble-pm-s3/README.md) | S3 BLE advertising + automatic light sleep | `esp32s3` |
| [`esp-wifi-ble-c3`](esp-wifi-ble-c3/README.md) | C3 Wi-Fi + BLE coexistence | `esp32c3-flash-basic` |
| [`esp-wifi-ble-s3`](esp-wifi-ble-s3/README.md) | S3 Wi-Fi + BLE coexistence | `esp32s3`, `esp32s3-psram` |
| [`esp-wifi-ble-s31`](esp-wifi-ble-s31/README.md) | S31 Wi-Fi + BLE/classic BT coexistence | `esp32s31-f-flash-radio` |
| [`esp-a2dp-sink-s31`](esp-a2dp-sink-s31/README.md) | S31 A2DP sink + AVRCP | `esp32s31-f-flash-radio` |
| [`esp-wakenet-dev`](esp-wakenet-dev/README.md) | WakeNet wake-word engine | S31 f-flash, S3 PSRAM |
| [`esp-audio-s31`](esp-audio-s31/README.md) | ES8311 + I2S capture/playback | C3/S3/S31 |
| [`esp-audio-loop-s31`](esp-audio-loop-s31/README.md) | I2S mic→speaker loopback | `esp32s31-flash` |
| [`esp-voice-loop-s31`](esp-voice-loop-s31/README.md) | WakeNet + VAD + Opus + I2S voice loop | `esp32s31-f-flash` |
| [`esp-voice-net-s31`](esp-voice-net-s31/README.md) | Voice loop + Wi-Fi/TLS/WS | `esp32s31-f-flash-voice` |
| [`esp-periph-dev`](esp-periph-dev/README.md) | Peripheral smoke + link probes | C3 flash-basic, S3, S31 flash |
| [`esp-xatom-probe`](esp-xatom-probe/README.md) | xatom S3 peripheral probe (AXP2101/QMI8658/ML307Y/radar/LED/button) | `esp32s3-psram` |
| [`esp-opus-dev`](esp-opus-dev/README.md) | Opus encode/decode probe | C3/S3/S31 |

The `c/`, `go/` and `py/` directories hold upstream language/FFI demos, not
ESP board probes.
