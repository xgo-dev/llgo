# esp-ble-s3

ESP32-S3 bare-metal BLE (NimBLE host + the S3 BT controller blob): scan,
advertising and a GATT peripheral.

## Build and run

```
llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
```

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-ble-s3:esp32s3-psram`.
