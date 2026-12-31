//go:build llgo && baremetal && esp32c3

package mbedtls

import _ "unsafe"

// esp32c3 links the soft-float (rv32imc ilp32) archive.
const (
	LLGoPackage = "link: -L${LLGO_PKG_DIR}/_lib -lmbedtls_llgo"
)

//go:linkname cfgHash C.llgo_mbedtls_cfg_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's config hash symbol so a
// missing or stale libmbedtls_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
