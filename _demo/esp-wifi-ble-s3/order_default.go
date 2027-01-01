//go:build !ble_first

package main

// Default order: WiFi STA first, then BLE (the sequence used by the
// previous S3 coexistence probe).
const bleFirst = false
