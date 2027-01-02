# esp-wifi-ble-c3

ESP32-C3 station + lwIP and NimBLE BLE coexistence probe. Copy
`creds_local.go.example` to the gitignored `creds_local.go`, fill in local
credentials, build for `esp32c3-flash-basic`, flash at 0x10000, and reset.

The probe brings BLE up first (the C3 controller asserts if WiFi has already
initialized the shared radio), scans, starts advertising, then brings up WiFi
STA and waits for DHCP by polling `wifi.GetIP()`. It prints arena and Go heap
samples at each stage and attempts TCP echo requests to 192.168.1.101:18080
while advertising stays active.

The probe is diagnostic: on the current C3 flash-basic SRAM layout it exposes
the shared-arena and Go-heap budget limits (see the BLE plan report); it
expects `B1`, `B2`, `B3`, `B0`, and `B4` markers when the memory budget allows
coexistence. Do not print credentials.
