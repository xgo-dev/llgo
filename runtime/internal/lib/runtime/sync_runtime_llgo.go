//go:build darwin || linux || windows || (llgo && wasm)

package runtime

import _ "unsafe"

var poolCleanup func()

//go:linkname sync_runtime_registerPoolCleanup sync.runtime_registerPoolCleanup
func sync_runtime_registerPoolCleanup(cleanup func()) {
	poolCleanup = cleanup
}
