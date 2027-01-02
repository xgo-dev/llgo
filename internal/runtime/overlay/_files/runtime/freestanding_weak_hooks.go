//go:build llgo && freestanding && !darwin && !linux && !windows && !(embedded && gc_nogc)

package runtime

import "unsafe"

//go:linkname weakRegister weak.runtime_registerWeakPointer
func weakRegister(p unsafe.Pointer) unsafe.Pointer { return gcWeakRegister(p) }

//go:linkname weakMakeStrong weak.runtime_makeStrongFromWeak
//go:nosplit
func weakMakeStrong(p unsafe.Pointer) unsafe.Pointer { return gcWeakMakeStrong(p) }

//go:linkname uniqueBlockCleanup unique.runtime_blockUntilEmptyCleanupQueue
func uniqueBlockCleanup(timeout int64) bool { _ = timeout; return true }
