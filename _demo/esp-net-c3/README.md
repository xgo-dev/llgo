# esp-net-c3

ESP32-C3 station + lwIP TCP/UDP probe. Copy `creds_local.go.example` to the
gitignored `creds_local.go`, fill in local credentials, build with `-tags creds_local`, and run a TCP echo
server on port 18080 and a UDP echo server on port 18081 at `192.168.1.101`
(or adjust the addresses in `main.go`). Build for `esp32c3-flash-basic`,
flash at 0x10000, and reset.

Expected markers: `net: ip <address>`, `net: resolve 192.168.1.101`,
`net: TCP OK ping-tcp`, `net: UDP OK ping-udp`, `net: DONE`.
Emulation cannot validate RF/DHCP/socket hardware integration.
