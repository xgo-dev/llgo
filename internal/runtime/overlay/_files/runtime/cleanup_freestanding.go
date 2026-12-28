//go:build llgo && freestanding

package runtime

import "unsafe"

// Cleanup is a handle to a registered cleanup function (Go 1.24+).
type Cleanup struct {
	id uint64
}

// Stop cancels a registered cleanup.
func (c Cleanup) Stop() { gcStopCleanup(c.id) }

func makeCleanupClosure[S any](cleanup func(S), arg S) func() {
	return func() {
		cleanup(arg)
	}
}

// AddCleanup attaches a cleanup function to ptr (Go 1.24+).
func AddCleanup[T, S any](ptr *T, cleanup func(S), arg S) Cleanup {
	if ptr == nil {
		gopanic(plainError("runtime.AddCleanup: ptr is nil"))
	}
	var argAny any = arg
	argEF := *(*efaceWord)(unsafe.Pointer(&argAny))
	if argEF.typ != nil {
		kind := (*rtABIType)(argEF.typ).kind & abiKindMask
		if (kind == abiKindPointer || kind == abiKindUnsafePtr) && argEF.data == unsafe.Pointer(ptr) {
			gopanic(plainError("runtime.AddCleanup: ptr is equal to arg, cleanup will never run"))
		}
	}
	if cleanup == nil {
		return Cleanup{}
	}
	cb := makeCleanupClosure(cleanup, arg)
	return Cleanup{id: gcAddCleanup(unsafe.Pointer(ptr), cb)}
}

//go:linkname fsReflectliteResolveNameOff internal/reflectlite.resolveNameOff
func fsReflectliteResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(ptrInModule, off)
}

//go:linkname fsReflectliteResolveTypeOff internal/reflectlite.resolveTypeOff
func fsReflectliteResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname fsSyncNotifyListCheck sync.runtime_notifyListCheck
func fsSyncNotifyListCheck(sz uintptr) { _ = sz }

//go:linkname fsSyncRegisterPoolCleanup sync.runtime_registerPoolCleanup
//go:nosplit
func fsSyncRegisterPoolCleanup(f func()) { _ = f }
