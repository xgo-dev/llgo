//go:build llgo && freestanding && !(embedded && gc_nogc)

package runtime

import _ "unsafe"

//go:linkname fsSyncRegisterPoolCleanup sync.runtime_registerPoolCleanup
//go:nosplit
func fsSyncRegisterPoolCleanup(f func()) {
	gcPoolCleanup = f
}
