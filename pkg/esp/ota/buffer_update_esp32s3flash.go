//go:build llgo && baremetal && esp32s3.flash

package ota

// bufferUpdate stages the image before touching flash on the ESP32-S3 OTA
// target: its WiFi ISR is serviced from the Go scheduler, and a flash cache
// suspend during a sector erase otherwise starves the radio for ~100 ms and
// kills the connection mid-download. The staged chunks live in the
// PSRAM-backed Go heap; C3 and S31 keep streaming directly.
var bufferUpdate = true
