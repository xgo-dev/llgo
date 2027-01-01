# esp-ble-s3

ESP32-S3 bare-metal BLE smoke using the NimBLE host backend.

The demo initializes BLE, scans for one second (60 ms interval / 40 ms
window), then starts a connectable legacy advertisement named `llgo-s3-ble`
and waits for the advertising-done event. It prints:

```
ble-s3: start
ble-s3: init ok ready= true backend= nimble
ble-s3: scan ok seen= <n>
ble-s3: adv ok
ble-s3: DONE
```

Build:

```sh
cd _demo/esp-ble-s3
env -u LLGO_ROOT LLGO_ROOT=/path/to/llgo-dev \
  llgo build -force-esp-clang -target=esp32s3 -obin -o /tmp/esp-ble-s3.bin .
```

The S3 target image is flashed at `0x0`:

```sh
esptool.py --chip esp32s3 --port /dev/cu.usbmodem585A0472461 \
  write_flash 0x0 /tmp/esp-ble-s3.bin
```

On the test board, a 256-byte block write is used because large blocks can
drop data on the USB-Serial/JTAG path.

The S3 NimBLE backend needs the vendor S3 BTDM/BTBB archives and two
stackful vendor tasks (controller and host). `pkg/esp/internal/vendortask`
provides the Xtensa swap backend; on S3 the proxy goroutine uses a 1 ms
timer sleep between vendor-task yields (see `yield_s3.go`).
