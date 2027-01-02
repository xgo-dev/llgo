# esp-ble-pair

BLE GATT/pairing demo. The ESP32-S3 runs `periph` (advertising + local
GATT server). The ESP32-C3 runs `central` (scan/connect/discover/read/write/
notify + security/bonding); a Linux BlueZ central on the same network (pi4) is
also used as an independent central for GATT and pairing checks.

Service `0xfff0` has characteristic `0xfff1` (`read|write|notify`, initial
value `hello-from-s3`) and `0xfff2` (`read|write`). The central reads the
initial value, writes `central-write-123`, reads it back, subscribes to
notifications (peripheral sends `notify-from-s3`), and pairs/bonds. The
peripheral prints `WRITE`, `SUBSCRIBED`, `notify sent`, `DISCONNECT`, and the
stored bond count at the end of the run.

Build and flash the S3 peripheral (app at 0x0):

```sh
(cd _demo/esp-ble-pair && llgo build -force-esp-clang -target=esp32s3 -obin \
  -o /tmp/ble-pair-s3.bin ./periph)
esptool.py --chip esp32s3 --port /dev/cu.usbmodem585A0472461 \
  write_flash 0x0 /tmp/ble-pair-s3.bin
```

On the BlueZ central, `gatttool` exercises the GATT data path (read/write/
readback/notify); `bluetoothctl` with a `NoInputNoOutput` agent exercises
pairing (answer `yes` to the `Accept pairing` prompt). After pairing,
`bluetoothctl info 24:58:7C:CE:38:7E` reports `Paired: yes` and `Bonded: yes`.

Expected C3 central serial output: `init ok backend= nimble`, `FOUND`,
`CONNECTED`, `MTU= 23`, `RW PASS`, `NOTIFY PASS`, `BOND PASS peers= 1`,
`DISCONNECT`, `DONE`. The C3 image is about 1.2 MB, so it needs a factory
partition larger than the 1 MiB default (the board's stock 2 MiB layout has a
1 MiB factory partition and will reject the image; a temporary partition table
with factory 0x10000..0x200000 was used for validation).

Expected S3 serial output: `init ok backend= nimble`, `bonds at-init = 1`
(after a prior pairing), `adv ok`, `CONNECT`, `bonds connect = 1`,
`WRITE handle= 16 ...`, `WRITE handle= 19 ...`,
`SUBSCRIBED handle= 16 cccd= 1`, `notify sent`, and `bonds at-end = 1` /
`DONE` at the end of the 120 s run. Both C3 and S3 restore NVS bonds at
startup (`ble_store_config_conf_init` in `ble_store_nvs.c`).

The S3 peripheral uses the level-2 hardware BT interrupt (`s3_isr_base.c`),
so the connection is serviced independently of the cooperative scheduler
poll interval. `time.Sleep` in the loop is only for event polling cadence.

ESP32-S31 uses the Bluedroid backend (`ble_glue_bluedroid.c`) for both roles.
Build the S31 peripheral (or central) with the radio target, which provides the
144 KiB OSAL SRAM arena used by the BT controller and Bluedroid tasks:

```sh
(cd _demo/esp-ble-pair && LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang \
  -target=esp32s31-f-flash-radio -obin -o /tmp/ble-pair-s31.bin ./periph)
```

The S31 peripheral advertises the same `llgo-s3-pair` name and GATT service;
expected output starts with `init ok backend= bluedroid`, `bonds at-init = N`,
`handles val= 42 wr= 45`, `adv ok`, then after a central connects:
`CONNECT`, `bonds connect = N`, `WRITE handle= 42 ...`, `WRITE handle= 45 ...`,
`SUBSCRIBED handle= 42 cccd= 1`, `notify sent`, `DISCONNECT`, and
`bonds disconnect = N`. The S31 central uses the same `central` program and
the same target; its pairing/bond count comes from the Bluedroid bond store
(NVS). The 144 KiB OSAL SRAM arena is tight at the 16 KiB vendor task stack
floor: a central scan can fail with `[sram] btdm alloc FAIL 12`. A 12 KiB
floor frees 16 KiB and lets both central GATT client and peripheral pairing
run without arena allocation failures, but it changes classic BT/A2DP stack
headroom and is kept as a separate decision from this demo.
