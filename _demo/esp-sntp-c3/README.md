# esp-sntp-c3

ESP32-C3 station + lwIP SNTP probe. Copy `creds_local.go.example` to the
gitignored `creds_local.go` and fill in local credentials; build with `-tags creds_local`. Run an NTP server
on UDP port 123 at `192.168.1.101` (or edit the address in `main.go`). Build
for `esp32c3-flash-basic`, flash at `0x10000`, and reset.

Expected markers: `sntp: ip <address>`, `sntp: synced <unix> wall <unix> valid
true time <unix>`, `sntp: PASS`. Emulation cannot validate RF/DHCP/socket
hardware integration.
