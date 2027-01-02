//go:build llgo && baremetal && esp32s31

package ota

// defaultChipID is ESP32-S31's image header chip id, used when the running
// partition has no readable image header.
const defaultChipID uint16 = 0x20
