# esp-sdcard-s3

ESP32-S3 bare-metal probe for `pkg/esp/sdcard`: brings an SD card up over
SPI, prints its capacity, does a block write/read round trip, and mounts a
`pkg/esp/fs` filesystem on the first 1 MiB of the card.

## Wiring

The demo drives the card on the GPSPI2 pins below; change the constants in
`main.go` to match your socket:

| Signal | Card pin | Demo GPIO |
|---|---|---|
| MOSI | CMD (DI) | 11 |
| MISO | DAT0 (DO) | 13 |
| SCLK | CLK | 12 |
| CS | DAT3 (CS) | 10 |
| VDD / VSS | 3.3 V / GND | |

A microSD-to-SPI breakout (or a board with a card slot wired to these pins)
is required. The card is powered from 3.3 V only.

## Build and flash

```
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
```

The image is a raw ROM image at flash offset 0x0. The demo is in the
`dev/test_esp_demos.sh` matrix as `esp-sdcard-s3:esp32s3`.

## Expected output

```
=== esp32s3 sdcard probe ===
S1 PASS blocks= 15523840 blockSize= 512 highCap= true capacityMiB= 7580
S2 PASS block 15523839 round trip
S3 PASS fs file: hello from esp32s3 sdcard
=== ALL DONE (SDCARD PASS) ===
```

Without a card (or with a wiring fault) `sdcard.Open` reports `esp/sdcard:
no card response` (ErrNoCard) or `esp/sdcard: timeout` (ErrTimeout) within
the bounded poll window.
