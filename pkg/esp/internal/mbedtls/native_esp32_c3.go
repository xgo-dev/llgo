//go:build llgo && baremetal && esp32c3

package mbedtls

// The C3 flash target links the soft-float (rv32imc ilp32) archive built by
// build-mbedtls-v611.sh. The archive is a sibling asset so the dev build's
// native-unit collector and linker can consume it without the old LLGoPackage
// link directive.

// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/_lib/libmbedtls_llgo.a -Wl,--end-group
import "C"

import _ "unsafe"

//go:linkname cfgHash C.llgo_mbedtls_cfg_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's config hash symbol so a
// missing or stale libmbedtls_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
