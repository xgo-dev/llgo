# esp-twai-s31: ESP32-S31 TWAI (CAN) self-test probe

Exercises `pkg/esp/twai` on the ESP32-S31 TWAIFD controllers without an
external CAN transceiver. The controller runs in self-test mode (`STM` +
`ILBP`) with TX and RX routed to the same GPIO pad (`twaiPin = 4`), so the
pad loops transmitted frames back into the controller's RX path and they pass
through its acceptance filter.

The demo checks:

- standard (11-bit) and extended (29-bit) frames at 125k, 250k, 500k and
  1 Mbit/s;
- acceptance filter matching, standard-ID rejection, switching to an
  extended-ID filter and rejection of standard frames by it;
- status reporting, `RecoverBusOff` refusal while not bus-off, and `Close`
  semantics;
- initialization in listen-only mode with unused TX/RX pins routed to the
  internal constant level.

## Build and flash

```
llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
esptool --chip esp32s31 -p /dev/cu.usbmodem2101 --baud 921600 \
    --after hard-reset write-flash <app-offset> app.bin.bin
```

`<app-offset>` is the app partition from the board's current partition table
(`0x10000` for a factory layout, or the active `ota_0` slot offset). Capture
the USB-Serial/JTAG console at 115200 baud; a passing run ends with
`esp-twai-s31: ALL PASS`.
