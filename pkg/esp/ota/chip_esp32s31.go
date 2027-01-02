//go:build llgo && baremetal && esp32s31

package ota

// bufferUpdate stages the image before touching flash on targets whose
// WiFi ISR is serviced from the Go scheduler: a flash cache suspend during
// sector erase otherwise starves the radio for ~100 ms and kills the
// connection mid-download. ESP32-S3 has enough PSRAM-backed heap for the
// staged image; C3 and S31 service WiFi from hardware interrupts.
var bufferUpdate = false

// defaultChipID is ESP32-S31's image header chip id, used when the running
// partition has no readable image header.
const defaultChipID uint16 = 0x20
