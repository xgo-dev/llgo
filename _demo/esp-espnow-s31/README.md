# esp-espnow-s31

ESP32-S31 ESP-NOW probe: brings up WiFi unassociated, initializes ESP-NOW
on channel 6, broadcasts periodic pings, learns a peer from received frames,
and unicasts an ack back. Pair with `_demo/esp-espnow-c3-peer` or
`_demo/esp-espnow-c3`.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x10000`.

## Expected output

```
=== esp32s31 baremetal ESP-NOW probe ===
E1 PASS init ver=... mac=...
E3 TX broadcast ok seq=...
E4 PASS unicast ack ok to=... n=...
=== ALL DONE (S31 ESPNOW TX+RX PASS) ===
```
