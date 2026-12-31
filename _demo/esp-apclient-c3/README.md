# esp-apclient-c3

ESP32-C3 SoftAP client probe: associates with the ESP32-S31 SoftAP
(`llgo-s31-ap`), gets a DHCP lease, scans, and fetches `http://192.168.4.1/`.
Run `_demo/esp-softap-s31` on the S31 board as the access point.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Flash at `0x10000` (bootloader + partition table already on the board).

## Expected output

```
SCAN PASS count=...
W4 PASS IP=192.168.4.x
HTTP PASS recv=...
=== ALL DONE (C3 AP CLIENT PASS) ===
```

The AP SSID/password (`llgo-s31-ap` / `llgopass123`) are constants in
`main.go`.
