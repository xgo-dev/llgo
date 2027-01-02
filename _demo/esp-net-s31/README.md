# esp-net-s31

End-to-end S31 network probe over the hard-float WiFi target. It connects as
a station, gets a DHCP address, then exercises TCP echo/throughput, UDP,
SNTP + wall clock, TLS 1.2/1.3 and WebSocket against a LAN peer.

Credentials live in the gitignored `creds_local.go` (`wifiSSID`, `wifiPass`);
the peer defaults to `192.168.1.101` (TCP `18080`, UDP `18081`, TLS `19443`,
WS `18082`).

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -tags creds_local -force-esp-clang \
  -target esp32s31-f-flash -obin -o net-s31.bin .
```

Flash the app at `0x20000` behind the matching S31 bootloader and partition
table. Expected markers: `net: CONNECTED`/`net: ip <ip>`, `net: TCP OK`,
`net: UDP OK`, `net: SNTP OK ... valid true`, `net: TLS OK`, `net: WS OK`,
and `net: DONE`. The peer must be reachable from the C3/S31 LAN address.
