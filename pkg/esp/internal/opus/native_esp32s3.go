//go:build llgo && baremetal && esp32s3

package opus

// esp32s3 links the Xtensa LX7 fixed-point archive built into _lib-s3.
// The archive is a sibling asset consumed by the dev native-unit linker.

// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/_lib-s3/libopus_llgo.a -Wl,--end-group -Wl,--wrap=_sbrk -Wl,--wrap=_sbrk_r
import "C"

import _ "unsafe"

//go:linkname cfgHash C.llgo_opus_build_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's build hash symbol so a
// missing or stale libopus_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
