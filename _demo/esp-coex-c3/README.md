# esp-coex-c3

ESP32-C3 WiFi + stdlib `net` + NimBLE coexistence probe: connects WiFi,
init+syncs BLE, performs an HTTP request while BLE scans, and prints the
WiFi arena watermarks.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Copy `creds_local.go.example` to `creds_local.go` (gitignored) and set the
AP credentials (the demo aborts without them). Flash at `0x10000`.

## Expected output

```
C1 PASS WiFi connected IP=...
C2 PASS BLE init+sync while WiFi active
C3 PASS WiFi+net during BLE scan: ... status=HTTP/1.0 200 OK
C4 PASS BLE scan during WiFi HTTP seen=...
C5 PASS coex cleanup wifiArenaFree=...
=== ALL DONE (COEX C1-C5 PASS) ===
```
