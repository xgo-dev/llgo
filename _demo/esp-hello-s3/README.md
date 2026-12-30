# esp-hello-s3

ESP32-S3 (Xtensa LX7) bare-metal runtime smoke: goroutines, channels,
timers, recover and Go's print formatting, with no ESP-IDF and no
peripherals.

## Build and run

```
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
esp-emu --chip esp32s3 --firmware app.img --console usb-jtag --timeout 30s
```

The demo is the emulator golden test `cl/TestS3HelloGolden` (golden file
`golden/esp32s3.txt`) and is also in the `dev/test_esp_demos.sh` matrix
as `esp-hello-s3:esp32s3`.
