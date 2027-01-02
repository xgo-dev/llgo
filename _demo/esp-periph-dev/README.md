# esp-periph-dev

Baremetal peripheral smoke for the llgo dev tree: `gpio`, `i2c`, `spi` and
`uart` from `pkg/esp`, plus compile/link probes for `wdt`, `twai`, `lpcore`,
`core1`, the storage stack (`fs`, `nvs`, `sdcard`), `usbhost` and the
display/camera/low-power packages (`lcd`, `camera`, `sleep`, `pm`), no
`goplus/lib` and no ESP-IDF.

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32c3-flash-basic -obin -o periph-c3.bin .
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s3 -obin -o periph-s3.bin .
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s31-flash -obin -o periph-s31.bin .
```

The pins are the ESP-IDF example defaults (I2C SDA 8 / SCL 9, SPI MOSI 11 /
MISO 12 / SCLK 13 / CS 10, UART1 TX 17 / RX 18) plus GPIO 4 for the GPIO
read-back check. On the C3 the UART1 smoke uses TX 5 / RX 6 because
GPIO17/18 are the flash and USB-Serial-JTAG pads. Output on the console (USB-Serial/JTAG) is one line per
driver: `gpio ok`, `i2c ...`, `spi ...`, `uart ...`, then `wdt enabled: ...`,
`twai ok`, `lpcore ok` (or `lpcore run: err` on the C3, which has no LP core),
`core1 idle: true`, `storage probes ok`, `sdcard probe ok`, `usbhost probe ok`,
`lcd probe ok`, `camera probe ok`, `sleep probe ok`, `pm probe ok`, then
`esp-periph-dev: done`. An error line names the step that failed; an I2C
transfer without a device on the bus is expected to report an error.
