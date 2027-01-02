# ESP32-C3 flash Wi-Fi setup probe

From this directory, with `LLGO_ROOT` pointing to this checkout:

```sh
llgo build -force-esp-clang -target esp32c3-flash-basic -obin -o app.bin .
```

The output is an app image for the C3 flash bootloader, not a standalone flash image. Use it with a matching bootloader and partition table. The probe contains no network configuration and calls only `wifi.Setup`. Its success marker is `wifi: setup ok`.

This is a link and bring-up probe, not a networking demo. Station, SoftAP
and APSTA flows are covered by `_demo/esp-wifi-assoc-c3`,
`_demo/esp-wifi-ip-c3`, `_demo/esp-net-c3` and `_demo/esp-softap-c3`
(`pkg/esp/wifi` supports C3 STA/SoftAP/APSTA with the C3 SAR/RF trusted
entropy provider; the IP stack lives in `pkg/esp/lwip`).
