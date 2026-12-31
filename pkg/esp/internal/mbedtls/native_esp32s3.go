//go:build llgo && baremetal && esp32s3

package mbedtls

import _ "unsafe"

// esp32s3 links the Xtensa LX7 archive built into _lib-s3.
const (
	LLGoPackage = "link: -L${LLGO_PKG_DIR}/_lib-s3 -lmbedtls_llgo"
)

//go:linkname cfgHash C.llgo_mbedtls_cfg_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's config hash symbol so a
// missing or stale libmbedtls_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
