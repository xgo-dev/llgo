# esp-wifi-ip-c3

ESP32-C3 station association plus lwIP/DHCP probe. Copy
`creds_local.go.example` to the gitignored `creds_local.go`, fill in local
credentials, build for `esp32c3-flash-basic`, flash at 0x10000, and reset.
The probe registers events, connects, brings up the lwIP station netif and
waits for a non-zero DHCP lease without printing credentials.

Expected markers: `ip: CONNECTED`, `ip: GOT_IP <address>`, `ip: PASS`.
Emulation cannot validate RF/DHCP.
