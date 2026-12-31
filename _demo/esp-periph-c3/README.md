# esp-periph-c3

ESP32-C3 bare-metal register-level probes for `pkg/esp/uart`, `spi`, `ledc`,
`rmt`, `i2s` and `adc` - no ESP-IDF, no FreeRTOS, no C glue.

Each probe pins the C3 guards as well as the happy path: UART0 is refused
(the console), UART1 loops TX into RX on one pad; SPI2 loops MOSI into MISO
on one pad; LEDC refuses channel 6 (the C3 has six channels) and reads the
armed duty back once the low-speed update latches; RMT loops TX0 into RX0
on one pad and checks the received symbols; I2S runs a full-duplex TX/RX
loopback on its single controller (DOUT and DIN on the same pad), which
also exercises the AHB-GDMA ring; ADC reads ADC1 channel 0 (GPIO0) with
the eFuse calibration.

## Build and flash

```
llgo build -target esp32c3-flash -goroutine-stack-size 8192 -obin -o app.bin .
esptool --chip esp32c3 -p /dev/cu.usbmodem1201 --baud 921600 --after hard-reset \
    write-flash 0x10000 app.bin
```

The C3 flash image is an app image validated by the ESP-IDF second-stage
bootloader at 0x0, so it is written at 0x10000.

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-periph-c3:esp32c3-flash` and is the emulator golden test
`cl/TestC3PeriphGolden` (golden file `golden/esp32c3.txt`).

In the emulator the UART and ADC models answer deterministically while the
SPI, RMT and I2S loopbacks are not modelled (SPI reads back 0xFF, RMT
receive times out, the I2S duplex read times out); on the board the same
probes exercise the real loopbacks (SPI echoes 0x55 0xAA, RMT receives the
sent symbols, the I2S RX DMA returns the TX pattern).
