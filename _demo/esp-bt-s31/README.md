# esp-bt-s31

ESP32-S31 Classic Bluetooth (SPP) + BLE dual-mode probe on the shared
Bluedroid BTDM stack (no NimBLE): bt.Init, ble.Init, SPP server on SCN 1,
peer connect/echo, and clean dual-mode deinit.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x10000`. Also runs under `esp-emu` (`esp32s31`).

## Expected output

```
B1 PASS bt.Init backend=bluedroid ready=true
B2 PASS ble.Init backend=bluedroid ready=true
B3 PASS SPP server listening on SCN 1
B4 PASS peer connected handle=... addr=...
B5 PASS dual-mode deinit clean
=== ALL DONE (S31 BTDM SPP+BLE B1-B5 PASS) ===
```
