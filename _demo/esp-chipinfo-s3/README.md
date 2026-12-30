# esp-chipinfo-s3

ESP32-S3 bare-metal chip identity probe: prints the values `pkg/esp/chipinfo`
reads from eFuse and from the SPI flash RDID (0x9F) command - model, wafer
revision, chip package, factory base MAC and the flash JEDEC ID.

## Build and flash

```
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
esptool --chip esp32s3 -p /dev/cu.usbmodem585A0472461 --baud 115200 \
    --after hard-reset write-flash 0x0 app.bin.bin
```

The image is a raw ROM image at flash offset `0x0` (no partition table on
this S3 setup). The CP2102N UART0 link drops bytes at esptool's default
block size, so flash with 256-byte blocks and `--no-compress`.

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-chipinfo-s3:esp32s3`.

## Output on the reference board

```
=== esp-chipinfo-s3 ===
model: ESP32-S3
wafer version: 0 . 2 revision 2
package: 0
mac: 24:58:7c:ce:38:7c
flash jedec id: 0x852018
flash jedec id (second read): 0x852018 consistent: true
=== DONE ===
```

The same board reports the same values through esptool:

```
Chip type:          ESP32-S3 (QFN56) (revision v0.2)
MAC:                24:58:7c:ce:38:7c
Flash Memory Information:
Manufacturer: 85
Device: 2018
Detected flash size: 16MB
```

(`Manufacturer: 85` + `Device: 2018` is the RDID byte trio 85 20 18, which
`chipinfo` reports as 0x852018 with the manufacturer in the high byte.)

## Stages

| stage | check |
|---|---|
| Read | `chipinfo.Read()`: eFuse model/revision/package/MAC + flash JEDEC ID |
| FlashID | a second `chipinfo.FlashID()` RDID read agrees with the first |
