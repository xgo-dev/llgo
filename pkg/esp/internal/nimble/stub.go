//go:build !llgo || !baremetal || llgo.idf || !esp32c3flash

// Package nimble provides the bare-metal ESP32-C3 BLE controller (ESP-IDF v6.1.1
// libbtdm_app_flash.a) and Apache NimBLE host stack for pkg/esp/ble.
package nimble
