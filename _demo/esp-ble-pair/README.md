# esp-ble-pair

BLE GATT/pairing demo. The ESP32-S3 runs `periph` (advertising + local
GATT server). A Linux BlueZ central on the same network (pi4) is the tested
central: scan/connect/discover/read/write/notify + security/bonding. The
`central` program is a C3 draft and currently fails at `ble.Init` with a
timeout (`code 31489`), so it is kept only as a starting point.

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

Expected S3 serial output: `init ok backend= nimble`, `bonds at-init = 1`
(after a prior pairing), `adv ok`, `CONNECT`, `bonds connect = 1`,
`WRITE handle= 16 ...`, `WRITE handle= 19 ...`,
`SUBSCRIBED handle= 16 cccd= 1`, `notify sent`, and `bonds at-end = 1` /
`DONE` at the end of the 120 s run. On S3 the NVS bond store restores keys at
startup (`ble_store_config_conf_init` enables restore for Xtensa); on C3 the
restore path is still disabled for heap-window reasons, so C3-side bonds are
not restored across reset.

The S3 peripheral uses the level-2 hardware BT interrupt (`s3_isr_base.c`),
so the connection is serviced independently of the cooperative scheduler
poll interval. `time.Sleep` in the loop is only for event polling cadence.
