//go:build llgo && baremetal && esp32c3flash && wifiarena48k

// Shrinking the C3 WiFi arena from 64 KiB to 48 KiB leaves part of the
// high-SRAM band unused. The Go heap window is fixed by the low .bss/.wifiiram
// layout; this tag is for builds that intentionally want the smaller arena.
package radio

// #cgo llgo CFLAGS: -DLLGO_WIFI_ARENA_BYTES=49152u
import "C"
