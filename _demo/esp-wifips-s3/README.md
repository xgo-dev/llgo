# esp-wifips-s3

ESP32-S3 bare-metal probe for the station modem power-save modes exposed as
`wifi.SetPowerSave` / `wifi.GetPowerSave`: readback of each mode, downlink
latency of an ordinary HTTP fetch vs. a server-delayed response (station idle
in modem sleep), whether the station stays associated, whether Start or a scan
disturb the setting, and the interaction with the `pm` NoLightSleep lock.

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
`esp-wifips-s3:esp32s3-psram`.

## Stages

| stage | check |
|---|---|
| S0 | `SetPowerSave` / `GetPowerSave` before a mode (driver mode NULL) -> `ESP_ERR_WIFI_MODE`; `SetPowerSave(3)` -> `ESP_ERR_INVALID_ARG`; `GetPowerSave` after `SetModeSTA` shows the driver default |
| pre-start | `SetPowerSave(MIN_MODEM)` before `Start` is what `S1` must read back |
| S1 | `GetPowerSave` right after `Start` |
| S2 | WiFi STA connect + DHCP |
| S3 | per mode (NONE / MIN_MODEM / MAX_MODEM): readback, 5 fast GETs to `www.baidu.com`, 3 delayed GETs to `httpbin.org/delay/2`, still-associated check |
| S4 | `wifi.Scan` while MIN_MODEM is in effect: AP count and PS readback after the scan |
| S5 | `pm.Configure(LightSleep: true)` while WiFi holds the NoLightSleep lock |

`psFastHost` (default `www.baidu.com`) and `psDelayHost`/`psDelayPath`
(default `httpbin.org` `/delay/2`) are overridable in `creds_local.go`.

## Measured behaviour on S3

* Readback matches the requested mode in all three modes.
* The fast GET is unaffected by PS (station-initiated traffic wakes the
  radio immediately): ~50-56 ms min in every mode.
* The delayed GET pays one wake cycle per response: relative to NONE, the
  min latency is about +60-90 ms for MIN_MODEM and +280-340 ms for
  MAX_MODEM, consistent with a ~100 ms beacon interval plus the default
  `listen_interval` of 3 (300 ms) in MAX_MODEM.
* No disconnect across the whole run (disconnects=0, IP kept).
* `SetPowerSave` survives `Start` and `wifi.Scan` (both used to force
  WIFI_PS_NONE); the port default when `SetPowerSave` is never called stays
  `PowerSaveNone`.
* With `pm.Configure(LightSleep: true)` the policy reports
  `lightSleepAllowed=false` while WiFi is up: the WiFi driver holds the
  NoLightSleep lock; the 80 MHz min-frequency step still applies.
