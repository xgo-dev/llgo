# esp-wifi-assoc-c3

ESP32-C3 station association probe. Copy `creds_local.go.example` to the
gitignored `creds_local.go`, fill in local network credentials, build for
`esp32c3-flash-basic`, flash at 0x10000, and reset. The probe registers WiFi
events, scans, connects, and reports the connected event without printing
credentials. It does not run a DHCP/IP stack, so the reported IP remains
0.0.0.0.

Expected marker: `assoc: CONNECTED` followed by `assoc: PASS`. Emulation cannot
validate RF entropy or association.
