# esp-softap-s31

SoftAP validation for the ESP32-S31 Wi-Fi stack. Brings up `llgo-s31-ap` on
channel 1, reports the AP address and associated station DHCP leases, and
echoes one TCP message per connection on port 18080.

Build and flash (S31 flash target):

```sh
env LLGO_ROOT=/path/to/llgo \
  /path/to/llgo build -force-esp-clang -target esp32s31-f-flash -obin -o app.bin .
~/.local/pipx/venvs/esptool/bin/python -m esptool --chip esp32s31 \
  -p /dev/cu.usbmodem2101 write-flash --flash-size 16MB 0x20000 app.bin
```

Expected console lines:

```
ap: up ip 192.168.4.1
ap: listen 18080
ap: AP_START
ap: sta connected aid 0
ap: station <mac> rssi <rssi> ip 192.168.4.2
ap: tcp echo ok 7
```

For WPA2 SoftAP, build with `-tags wpa2`: the demo configures
`AuthMode: wifi.AuthWPA2PSK` with password `llgopass123`. For APSTA, copy
`creds_local.go.example` to the gitignored `creds_local.go` with the local
upstream AP credentials and build with `-tags apsta,creds_local` (combine
with `wpa2` if desired).
