//go:build !llgo || !baremetal || (!esp32c3flash && !esp32s3)

// Package nimble has a real backend only on ESP32-C3 flash builds; other
// targets use the package's stub and pkg/esp/ble's own stub bindings.
package nimble
