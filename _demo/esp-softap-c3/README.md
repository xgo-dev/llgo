# esp-softap-c3

Open SoftAP validation for the ESP32-C3 Wi-Fi stack. Brings up
`llgo-c3-ap` on channel 1, reports the AP address and associated station
DHCP leases, and echoes one TCP message per connection on port 18080.

Build and run in esp-emu (the emulator joins the firmware AP with
`--wifi-fw-ap-password ""`):

```sh
env LLGO_ROOT=/path/to/llgo \
  /path/to/llgo build -force-esp-clang -target esp32c3-flash-basic -obin -o app.bin .
esp-emu --chip esp32c3 --firmware app.bin --console usb-jtag \
  --wifi-fw-ap-password "" --timeout 15s
```

For a real ESP32-C3 board, copy `creds_local.go.example` to the gitignored
`creds_local.go` with the local AP credentials and build APSTA with
`-tags apsta,creds_local`. Back up the flash first and write the app image
at the C3 factory offset `0x10000` (the demo image may need the large C3
partition table).
Expected console lines:

```
ap: up ip 192.168.4.1
ap: listen 18080
ap: AP_START
ap: sta connected aid 0
ap: station <mac> rssi <rssi> ip 192.168.4.2
ap: tcp echo ok 7
```

APSTA validation uses the emulator's built-in WPA2 AP (`myssid`/`mypassword`):

```sh
env LLGO_ROOT=/path/to/llgo \
  /path/to/llgo build -tags apsta -force-esp-clang -target esp32c3-flash-basic -obin -o app.bin .
```

For TCP from the host, add `--net
'user,net=10.0.2.0/24,hostfwd=tcp:127.0.0.1:18080-192.168.4.1:18080'`
and connect to `127.0.0.1:18080`; the emulator's station joins the firmware
AP and receives a DHCP lease (`192.168.4.2`), while the firmware station
gets `10.0.2.2` from the emulator AP.

For WPA2 SoftAP, build with `-tags wpa2`: the demo configures
`AuthMode: wifi.AuthWPA2PSK` with password `llgopass123`. The same tag applies
when combining with APSTA (`-tags wpa2,apsta,creds_local`).
