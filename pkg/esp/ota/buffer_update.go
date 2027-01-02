//go:build !(llgo && baremetal && esp32s3.flash)

package ota

// bufferUpdate stages an update image in memory before touching flash when
// the target's radio cannot survive a flash cache suspend during sector
// erase. Only the ESP32-S3 OTA target (esp32s3-psram-flash) enables it; C3
// and S31 service WiFi from hardware interrupts and stream directly.
var bufferUpdate = false
