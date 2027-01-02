# esp-wifi-ble-s31

ESP32-S31 coexistence probe for WiFi station + Bluedroid BLE + classic BT.
Copy `creds_local.go.example` to the gitignored `creds_local.go`, then build
for the radio-flash target:

```sh
env LLGO_ROOT=/path/to/llgo \
  /path/to/llgo build -force-esp-clang -target esp32s31-f-flash-radio \
  -obin -o app.bin .
~/.local/pipx/venvs/esptool/bin/python -m esptool --chip esp32s31 \
  -p /dev/cu.usbmodem2101 write-flash --flash-size 16MB 0x20000 app.bin
```

The probe brings up WiFi first (scan + direct connect + DHCP), then BLE
init/scan/advertising, then the classic Bluedroid host/name/discoverable
state. It prints OSAL arena usage/free, the WiFi SRAM scratch watermark, and
BT controller malloc/free counters at each stage. Expected markers are
`W1`, `W0`, `B1`, `B2`, `B3`, `C1`, `C2`, `B4`, and `=== WIFI+BLE+BT DONE ===`.
Do not commit or print real credentials.
