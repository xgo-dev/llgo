//go:build llgo && baremetal && esp32c3flash && wifiarena48k

// Shrinking the C3 WiFi arena from 60 KiB to 48 KiB returns 12 KiB to the Go
// heap window. The blob keeps ~34 KiB live; builds that need the heap window
// more than the arena headroom (net/http, WebSocket handshakes) select this
// tag.
package radio

// #cgo llgo CFLAGS: -DLLGO_WIFI_ARENA_BYTES=49152u
import "C"
