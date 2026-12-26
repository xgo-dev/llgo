//go:build llgo && baremetal && (esp32c3 || esp32s31)

package opus

import _ "unsafe"

const (
	LLGoPackage = "link: -L${LLGO_PKG_DIR}/_lib -lopus_llgo"
)

//go:linkname cfgHash C.llgo_opus_build_hash
var cfgHash uint32

// EnsureLinked references the prebuilt archive's build hash symbol so a
// missing or stale libopus_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
