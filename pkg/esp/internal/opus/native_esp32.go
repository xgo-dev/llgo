//go:build llgo && baremetal && (esp32c3 || esp32s31)

package opus

// C3 and S31 link the prebuilt fixed-point soft-float-compatible archive in
// _lib. The archive is a sibling asset consumed by the dev native-unit linker.

// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/_lib/libopus_llgo.a -Wl,--end-group -Wl,--wrap=_sbrk -Wl,--wrap=_sbrk_r
import "C"

import _ "unsafe"

//go:linkname cfgHash C.llgo_opus_build_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's build hash symbol so a
// missing or stale libopus_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
