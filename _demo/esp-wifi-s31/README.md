# esp-wifi-s31

ESP32-S31 station scan, association and DHCP probe. It initializes the shared
S31 radio/Bluedroid OSAL path, scans, locks the configured BSSID/channel, and
waits for `EvStaConnected` and `EvGotIP`.

Credentials live in the gitignored `creds_local.go` (`wifiSSID`, `wifiPass`).

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -tags creds_local -force-esp-clang \
  -target esp32s31-f-flash -obin -o wifi-s31.bin .
```

Flash the app at `0x20000`. Expected markers: `conn: setup ok`,
`conn: CONNECTED ip <ip>` and `conn: GOT_IP <ip>`; on failure it prints
`conn: disconnected` or `conn: timeout ip 0.0.0.0`. Emulation cannot validate
the S31 RF/entropy path or the AP.
