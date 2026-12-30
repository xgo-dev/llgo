# esp-net-s3

ESP32-S3 bare-metal verification of the shared network-layer packages:
WiFi STA link (DHCP), SNTP time sync into `pkg/esp/wallclock`, and a
WebSocket handshake + text echo over `pkg/esp/ws` on `pkg/esp/net`.

## Gates

1. WiFi scan, connect, DHCP (`IP:` line).
2. `sntp.Sync` anchors `pkg/esp/wallclock` and `time.Now` reports the
   synced calendar year.
3. `ws.HandshakeURL` + `WriteMessage(OpText)` + `ReadMessage` echoes
   `hello from esp32s3` (skipped when `wsAddr` is empty).

## Build and flash

1. Copy `creds_local.go.example` to `creds_local.go` (gitignored) and set
   the AP credentials and the WebSocket echo endpoint (`wsAddr`).
2. Build for the PSRAM profile:

```
llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
```

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-net-s3:esp32s3-psram`.
