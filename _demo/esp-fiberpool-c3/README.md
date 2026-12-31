# esp-fiberpool-c3

ESP32-C3 flash (XIP) runtime probe for the 12 KiB main fiber stack and the
80 KiB fiber stack pool: at `-goroutine-stack-size 6144` the pool holds one
12 KiB main slot plus eleven 6 KiB single slots. It checks main-stack
recursion, spawns 13 concurrent goroutines (the 12th creation falls back to
the GC heap and prints `[fiberpool] exhausted`), then panics to exercise the
C3 early-panic report on the 12 KiB main stack.

## Build and flash

```bash
llgo build -target esp32c3-flash -goroutine-stack-size 6144 -obin -o app.bin .
esptool --chip esp32c3 -p /dev/cu.usbmodem1201 --baud 921600 --after hard-reset \
    write-flash 0x10000 app.bin
```

The C3 flash app is written at `0x10000` behind the ESP-IDF second-stage
bootloader at `0x0` and the partition table at `0x8000`. The panic report
uses the USB-Serial/JTAG console; the core parks after the report.

## Expected output

```
c3pool: start
c3pool: main-stack recursion 1176
[fiberpool] exhausted: slots=12 newproc=12
c3pool: fallback goroutines 13 sum 78
llgo panic: c3pool-panic
at sp=0x...
goroutine ... [running]:
#0 pc=0x...
...
[panic-park] state frozen for JTAG attach
```
