# esp-wifi-ble-s3

ESP32-S3 bare-metal Wi-Fi STA + NimBLE BLE coexistence probe.

The default order brings up Wi-Fi STA (scan, WPA2 association, DHCP), then
BLE init, runs an active BLE scan while issuing repeated TCP echo requests
over Wi-Fi, starts BLE advertising, and does one final TCP request. Build with
`-tags ble_first` to initialize BLE first and verify that the later Wi-Fi
Setup leaves the BLE controller alive.

For the emulator, use the gateway defaults (`myssid` / `mypassword`,
`peerHost=192.168.4.1`) with a TCP echo server on host port 18080. For a board,
copy `creds_local.go.example` to the gitignored `creds_local.go`, set the AP
credentials and `peerHost` (with TCP echo on port 18080), then build with
`-tags creds_local`:

```sh
llgo build -tags creds_local -force-esp-clang -target=esp32s3-psram \
  -goroutine-stack-size 8192 -obin -o /tmp/esp-wifi-ble-s3.bin .
```

Expected markers: `wbs3: W1 PASS wifi ip ...`, `wbs3: B1 PASS ble init`,
`wbs3: B2 PASS ble scan seen ...`, `wbs3: B3 PASS ble advertising`,
`wbs3: W2 round ... TCP OK`, `wbs3: PASS`.
