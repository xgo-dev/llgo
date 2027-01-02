# espnow-probe

Two-board ESP-NOW probe for the C3 and S31 backends. Both nodes start a
WiFi station without associating, initialize ESP-NOW on channel 1, add the
broadcast peer, broadcast a `HELLO:<mac>` frame, then exchange a unicast
`PING`/`PONG` and report the MAC-layer send confirmation.

Expected markers on the board whose unicast is acknowledged:

```
espnow-probe: own mac <mac>
espnow-probe: broadcast success
espnow-probe: rx from <peer> len 4 data PING
espnow-probe: PONG sent success
...
espnow-probe: PING success
espnow-probe: rx from <peer> len 4 data PONG
espnow-probe: PASS
```

## Build and run

```sh
# C3
llgo build -force-esp-clang -target esp32c3-flash-basic -obin -o espnow-c3.bin .
# S31
llgo build -force-esp-clang -target esp32s31-f-flash -obin -o espnow-s31.bin .
```

Flash both boards and reset them within a few seconds of each other. No
WiFi credentials are required; both nodes stay on channel 1. On S31 the
ESP-NOW package starts the shared WiFi poller so the TXQ service runs even
when the application does not subscribe to WiFi events.
