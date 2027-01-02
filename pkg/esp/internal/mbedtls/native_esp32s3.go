//go:build llgo && baremetal && esp32s3

package mbedtls

// esp32s3 links the Xtensa LX7 archive built into _lib-s3.

// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/_lib-s3/libmbedtls_llgo.a -Wl,--end-group
import "C"

import _ "unsafe"

//go:linkname cfgHash C.llgo_mbedtls_cfg_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's config hash symbol so a
// missing or stale libmbedtls_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
