# esp-espnow-c3-peer

ESP32-C3 ESP-NOW peer probe: starts the WiFi driver unassociated, sets
channel 6, broadcasts periodic pings, learns a peer from received frames,
and unicasts an ack back. Run with `_demo/esp-espnow-s31` on a second board.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Flash at `0x10000`.

## Expected output

```
=== esp32c3 baremetal ESP-NOW peer probe ===
E1 PASS init ver=... mac=...
E3 TX broadcast ok seq=...
E4 PASS unicast ack ok to=... n=...
=== ALL DONE (C3 ESPNOW TX+RX PASS) ===
```

If no peer answers within the timeout it prints
`=== C3 ESPNOW incomplete recv=... acks=... ===`.
