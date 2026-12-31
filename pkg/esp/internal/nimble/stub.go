//go:build !llgo || !baremetal || !(esp32c3flash || esp32s3)

// Package nimble provides the bare-metal ESP32-C3/ESP32-S3 BLE controller
// (ESP-IDF v6.1.1 libbtdm_app_flash.a) and Apache NimBLE host stack for pkg/esp/ble.
package nimble
