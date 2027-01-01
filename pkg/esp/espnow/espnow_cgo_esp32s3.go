//go:build llgo && baremetal && esp32s3

package espnow

// The S3 esp_now glue is the shared sibling C file in this package. The
// flag-only import "C" preamble supplies the S3 vendor include path; the
// libespnow.a archive and ROM linker scripts come from internal/radio's
// LDFLAGS (imported by espnow_baremetal_esp32s3.go).

// #cgo llgo CFLAGS: -I${SRCDIR}/../internal/blobs/esp32s3/_include
import "C"
