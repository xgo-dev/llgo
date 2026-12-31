# esp-temp-c3

ESP32-C3 register-level temperature sensor smoke test: Install/Start, one
`ReadMilliC` reading per second for 20 seconds, then Stop/Uninstall. Values
are printed as integer milli-degrees.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Flash at `0x10000`.

## Expected output

```
=== esp32c3 baremetal pkg/esp/temp probe ===
T0 install ok
T1 start ok
...
DONE 20 reads ok, no jumps over 2C
```
