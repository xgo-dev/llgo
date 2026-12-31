# esp-coex-s3

ESP32-S3 bare-metal WiFi + BLE coexistence probe: the WiFi STA stays
associated and drives DNS + TCP traffic through the stdlib `net` package
(`pkg/esp/lwip`) while the NimBLE host runs an active BLE scan, exercising
the shared 2.4 GHz radio through `libcoexist.a`.

## Build and flash

Copy `creds_local.go.example` to `creds_local.go` (gitignored) to set the
AP credentials; without them the demo stops right after `wifi.Start()`.

```
llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
esptool --chip esp32s3 -p /dev/cu.usbmodem585A0472461 --baud 115200 \
    --after hard-reset write-flash 0x0 app.bin.bin
```

The image is a raw ROM image at flash offset `0x0` (no partition table on
this S3 setup). The CP2102N UART0 link drops bytes at esptool's default
block size, so flash with 256-byte blocks and `--no-compress`.

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-coex-s3:esp32s3-psram`.

## Stages

| stage | check |
|---|---|
| S1 | WiFi STA connect + DHCP (`wifi.IPString`) |
| S2 | `ble.Init()` + NimBLE sync while WiFi is live |
| S3 | WiFi DNS/TCP fetch every ~0.5 s during a 4 s BLE scan (`fails`, `avgMs`, `maxMs`) |
| S4 | BLE active scan (100/40 ms, filter dup) delivers advertisements (`seen`, `scanMs`) |
| S5 | `ble.Deinit()` and lwIP arena watermark (`wifi.HeapFree()`) |

`coexHost` (default `www.baidu.com`, overridable in `creds_local.go`) is the
HTTP/1.0 endpoint fetched over port 80.

## Coexistence wiring on S3

`pkg/esp/internal/radio/_wrap/osi.c` forwards the WiFi OSI `_coex_*` hooks to
`libcoexist.a` for `CONFIG_IDF_TARGET_ESP32S3` (same table as the IDF S3
`esp_adapter.c`). The BLE path (`pkg/esp/internal/nimble/_wrap/btdm_s3.c`)
calls `espradio_coex_pre_init_once()`, `coex_init()` and `coex_enable()` the
same way the C3 path does.

Measured on hardware with this demo (3 runs each): with the hooks wired the
HTTP fetch during the BLE scan averages ~130 ms (max ~230 ms) and the scan
finishes at ~4.08 s; with the `_coex_*` hooks stubbed the same fetch averages
1.2–2.9 s (max ~3.1 s) and the scan drags to 4.5–7.1 s. BLE sees fewer
advertisements while coex time-slices the radio (it gives the antenna away
during WiFi activity), which is the expected arbitration result.
