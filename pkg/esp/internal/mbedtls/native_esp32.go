//go:build llgo && baremetal && esp32s31

package mbedtls

import _ "unsafe"

// esp32s31 links the hard-float (rv32imafc ilp32f) archive: the chip's radio
// blobs and newlib are hard-float, so the codec must match their ABI.
const (
	LLGoPackage = "link: -L${LLGO_PKG_DIR}/_lib-f -lmbedtls_llgo"
)

//go:linkname cfgHash C.llgo_mbedtls_cfg_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's config hash symbol so a
// missing or stale libmbedtls_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
