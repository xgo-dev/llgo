# esp-ble-bond

BLE peripheral probe for NVS-backed bond storage: prints the peers rebuilt
from NVS at boot, advertises the `llgo-bond-probe` GATT service with
Just Works + bonding, and reports newly stored bonds. Run it with
`_demo/esp-ble-bond-central` on a second board to pair; reboot to check that
the bond survives.

## Build

```bash
# ESP32-C3
llgo build -target esp32c3-flash -goroutine-stack-size 8192 -obin -o app.bin .
# ESP32-S31 (Bluedroid)
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

## Expected output

```
READY backend ...
BOOT_BONDS 0
ADVERTISING as llgo-bond-probe
...
EVT connect ... / bond stored ...
```

After a reset with a stored bond: `BOOT_BONDS 1 <addr>/<type>`.
