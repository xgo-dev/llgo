# esp-ble-bond-central

BLE central probe paired with `_demo/esp-ble-bond`: scans for the
`llgo-bond-probe` peripheral, connects, requests Just Works pairing with
bonding, and then runs a second connection using the stored bond.

## Build

```bash
# ESP32-C3
llgo build -target esp32c3-flash -goroutine-stack-size 8192 -obin -o app.bin .
# ESP32-S31 (Bluedroid)
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

## Expected output

```
BOOT_BONDS 0
FOUND peer ... type ...
CONNECT status 0 conn ...
...
done
```

Run again after reset to see `BOOT_BONDS 1` and reconnect without pairing.
