# esp-apsta-c3

ESP32-C3 WiFi APSTA probe: SoftAP (`llgo-c3-apsta`, DHCP server, channel 6)
and a STA link run simultaneously while a TCP echo listener on `:8080`
serves the STA address. It also checks stop/restart and four concurrent
connections against the lwIP pools.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Copy `creds_local.go.example` to `creds_local.go` (gitignored) to set the
STA AP credentials; without them the STA checks are reported as skipped.
Flash at `0x10000`.

## Expected output

```
A2 PASS apip=192.168.4.1 staip=... stas=0 arenaFree=... arenaMin=...
A3 self-dial PASS echo=ping
A4 PASS ...
A6 PASS round 1 conns=4 arenaFree=...
A5 PASS restart ...
=== ALL DONE (APSTA PASS) ===
```
