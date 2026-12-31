# esp-nvs-c3

ESP32-C3 bare-metal NVS v2 persistence probe on internal SPI flash:
initializes NVS, increments a boot counter across resets, round-trips all
value types, verifies uncommitted entries are discarded on Close, and
checks Keys/Delete plus deinit/re-init remount.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Flash at `0x10000` with a partition table containing an `nvs` data
partition at `0x9000` (the stock 4 MB layout works).

## Expected output

```
=== esp32c3 baremetal pkg/esp/nvs probe ===
N1 PASS Init stats used=... free=... avail=... total=... ns=...
N2 PASS boot_cnt committed = ...
N3 PASS all types + uncommitted discard verified
N4 PASS flash remount + Keys=... stats used=... ns=...
=== ALL DONE (NVS N1-N4 PASS boot_cnt=...) ===
```
