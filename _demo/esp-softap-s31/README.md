# esp-softap-s31

Open SoftAP validation for the ESP32-S31 WiFi stack. Brings up
`llgo-s31-ap` on channel 1, reports the AP address and associated station
DHCP leases, and echoes one TCP message per connection on port 18080.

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

A client connected to `llgo-s31-ap` should receive a `192.168.4.x` DHCP
lease from the AP's built-in server and can echo data at `192.168.4.1:18080`.
