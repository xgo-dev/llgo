# esp-softap-c3

ESP32-C3 industrial reliability probe: hardware WDT enable/feed, SoftAP
`llgo-c3-ap` with bare-metal DHCP server (`192.168.4.1/24`) and a TCP
provisioning listener on `:80`, then WiFi AutoReconnect backoff/recovery
and clean WDT disable.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Optionally copy `creds_local.go.example` to `creds_local.go` (gitignored)
for the STA reconnect gate. Flash at `0x10000`.

## Expected output

```
P1 PASS hardware WDT armed (8000ms) & fed cleanly
P2 PASS SoftAP up ssid=llgo-c3-ap ch=6 ip=192.168.4.1 stas=...
P3a PASS AutoReconnect triggered phase=...
P3b PASS STA recovered IP=...
P3c PASS intentional Disconnect stayed idle
P4 PASS hardware WDT disarmed cleanly
=== ALL DONE (WDT+SoftAP+AutoReconnect PASS) ===
```
