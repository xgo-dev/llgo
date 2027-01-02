//go:build llgo && baremetal && esp32c3flash

package espnow

// The C3 esp_now glue is a sibling C file in this package. The flag-only
// import "C" preamble gives the collector the vendor include path; the
// libespnow.a archive and ROM linker scripts come from internal/radio's
// LDFLAGS (imported by espnow_baremetal_esp32c3.go).

// #cgo llgo CFLAGS: -I${SRCDIR}/../internal/blobs/esp32c3/_include
import "C"
