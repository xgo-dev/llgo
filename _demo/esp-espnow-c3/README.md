# esp-espnow-c3

ESP32-C3 ESP-NOW probe: brings up the WiFi driver unassociated, initializes
ESP-NOW on channel 6, checks version/MAC, adds broadcast and encrypted
peers, sends broadcast frames, and exercises error/reinit paths.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Flash at `0x10000`. It can run alongside `_demo/esp-espnow-s31` or
`_demo/esp-espnow-c3-peer` on another board.

## Expected output

```
E1 PASS init ver=... mac=...
E2 PASS peers total=... encrypted=...
E3 PASS broadcast x3 confirmed
E4 PASS error-path unknown=NOT_FOUND unicast-no-ack=fail
E5 PASS deinit+reinit dropped=... recv=... arenaFree=...
=== ALL DONE (ESPNOW E1-E5 PASS) ===
```
