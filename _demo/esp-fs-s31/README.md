# esp-fs-s31: ESP32-S31 flash filesystem persistence probe

Exercises `pkg/esp/fs` on the ESP32-S31 internal SPI flash with no ESP-IDF,
no FreeRTOS and no C glue.

The program mounts the data partition labelled `storage` (1 MiB at flash
offset `0x200000`, well past the app image at `0x10000`), falling back to
that fixed range when the partition table has no such entry. It runs a
multi-boot sequence:

1. **Boot 1** formats the partition (first run), creates `/dir/sub`, writes
   `/dir/hello.txt` and a 160 KiB `/dir/sub/big.bin`, then renames
   `hello.txt` to `hi.txt` and removes a temporary file.
2. **Boot 2** mounts without formatting, verifies the files and the large
   file byte-for-byte, overwrites `hi.txt`, renames it to `final.txt`, and
   removes another temporary file.
3. **Boot 3** verifies the updated tree, then removes the large file and its
   directory.
4. **Boot 4+** verifies that the delete survived the reset.

Each boot increments `/boot.count`, so the console shows which phase ran.

## Build and flash

The partition table used for the board check is:

```
# Name,   Type, SubType, Offset,  Size
nvs,      data, nvs,     0x9000,  0x6000
phy_init, data, phy,     0xf000,  0x1000
factory,  app,  factory, 0x10000, 0x1f0000
storage,  data, 0x83,    0x200000,0x100000
```

Build and flash:

```
llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
esptool --chip esp32s31 -p /dev/cu.usbmodem2101 --baud 921600 \
    --after hard-reset write-flash 0x10000 app.bin.bin
```

Reset between boots (esptool `--after hard-reset` or the board reset button)
and capture the USB-Serial/JTAG console to see `BOOT1 PASS` ... `BOOT4 PASS`.
