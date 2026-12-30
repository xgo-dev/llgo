# esp-usbhost-s3: ESP32-S3 USB OTG host enumeration + HID keyboard probe

Exercises `pkg/esp/usbhost` on the ESP32-S3 native USB OTG port: the DWC2
core is brought up in host mode with the internal full-speed PHY, the
attached device is enumerated and its device/config/interface/endpoint
descriptors and strings are printed. A HID boot keyboard is then opened
(SET_PROTOCOL boot, SET_IDLE 0) and its 8-byte input reports are polled.

## Wiring

The OTG port is the USB connector wired to **GPIO19 (D-) / GPIO20 (D+)** -
the same pads USB-Serial/JTAG uses. Once the host controller selects the
internal PHY, USB-Serial/JTAG stops working, so watch the console on
**UART0** (`/dev/cu.usbmodem585A0472461`, CP2102N). The controller does not
drive VBUS: use a USB OTG adapter that supplies or accepts 5 V so the
attached device is powered.

## Build and flash

```
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
esptool --chip esp32s3 -p /dev/cu.usbmodem585A0472461 --baud 115200 \
    --after hard-reset write-flash 0x0 app.bin.bin
```

The image is a raw ROM image at flash offset `0x0` (there is no partition
table on this S3 setup). This board's CP2102N link drops bytes on large
blocks, so if esptool reports RAM/flash checksum errors, lower its block
sizes (`ESPLoader.ESP_RAM_BLOCK` and `StubMixin.FLASH_WRITE_SIZE`, e.g. to
`0x100`) and flash uncompressed.

Expected UART0 output after reset:

```
usbhost-s3: start
usbhost-s3: host controller up, plug a USB device into the OTG port
usbhost-s3: connected, speed: full
device: speed=full addr=1 vid=... pid=... ...
```

If nothing is plugged into the OTG port the program keeps polling the root
port silently.
