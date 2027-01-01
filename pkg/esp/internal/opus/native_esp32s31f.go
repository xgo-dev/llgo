//go:build llgo && baremetal && esp32s31 && esp32s31.f

package opus

// Hard-float ESP32-S31 (esp32s31.f) links the fixed-point archive built with
// the ilp32f ABI; it must not be mixed with the soft-float _lib archive.

// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/_lib-f/libopus_llgo.a -Wl,--end-group -Wl,--wrap=_sbrk -Wl,--wrap=_sbrk_r
import "C"

import _ "unsafe"

//go:linkname cfgHash C.llgo_opus_build_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's build hash symbol so a
// missing or stale libopus_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
