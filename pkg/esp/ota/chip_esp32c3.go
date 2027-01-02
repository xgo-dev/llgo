//go:build llgo && baremetal && esp32c3

package ota

// defaultChipID is ESP32-C3's image header chip id, used when the running
// partition has no readable image header.
const defaultChipID uint16 = 5
