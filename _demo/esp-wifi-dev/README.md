# ESP32-C3 flash Wi-Fi setup probe

From this directory, with `LLGO_ROOT` pointing to this checkout:

```sh
llgo build -force-esp-clang -target esp32c3-flash-basic -obin -o app.bin .
```

The output is an app image for the C3 flash bootloader, not a standalone flash image. Use it with a matching bootloader and partition table. The probe contains no network configuration and calls only `wifi.Setup`. Its success marker is `wifi: setup ok`.

This is a link and bring-up probe, not a networking demo. Full radio setup is not yet verified. Station association and AP startup are disabled until the target has a trusted entropy source. The port does not include lwIP or DHCP.
