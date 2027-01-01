//go:build ble_first

package main

// BLE-first order checks that a later WiFi Setup does not reset the live
// BLE controller (shared modem power domain refcount).
const bleFirst = true
