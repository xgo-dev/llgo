# esp-periph-s3

ESP32-S3 bare-metal register-level probes for `pkg/esp/gpio`, `wdt`,
`uart`, `i2c` and `spi` - no ESP-IDF, no FreeRTOS, no C glue.

## Build and flash

```
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
```

The image is a raw ROM image at flash offset 0x0. The demo is in the
`dev/test_esp_demos.sh` matrix as `esp-periph-s3:esp32s3` and is the
emulator golden test `cl/TestS3PeriphGolden` (golden file
`golden/esp32s3.txt`).
