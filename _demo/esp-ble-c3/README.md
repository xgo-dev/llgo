# esp-ble-c3

ESP32-C3 NimBLE probe: BLE init + sync, a 3-second active scan, a GATT
server with advertising, stop/deinit, and clean re-init.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Flash at `0x10000`.

## Expected output

```
B1 PASS init+sync backend=nimble ready=true
B2 PASS scan total=... named=...
B3 PASS gatts handle=... advertising started
B4 PASS advertising stopped
B5 PASS deinit
=== ALL DONE (BLE B1-B5 PASS) ===
```
