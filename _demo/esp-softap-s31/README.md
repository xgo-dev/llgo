# esp-softap-s31

ESP32-S31 SoftAP probe: brings up `llgo-s31-ap` and serves HTTP on
`192.168.4.1:80`, printing client association, DHCP leases, and HTTP
requests. Use with `_demo/esp-apclient-c3` as the client.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x10000`. Connect a laptop/phone to `llgo-s31-ap`
(password `llgopass123`) and open `http://192.168.4.1/`.

## Expected output

```
=== esp32s31 baremetal SoftAP probe ===
AP PASS up ssid=llgo-s31-ap ch=6 ip=192.168.4.1
...
=== AP DONE ===
```
