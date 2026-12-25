//go:build llgo

package runtime

import "unsafe"

// Optional CGo environment synchronization hooks for POSIX targets.
// Registered automatically by CGo package init() so pure-Go binaries on Linux
// keep zero libc dependency while os.Setenv/os.Unsetenv/os.Clearenv propagate
// to libc getenv() whenever any package imports "C".

//llgo:cdecl
type rtCSetenvFn func(name, value *byte, overwrite int32) int32

//llgo:cdecl
type rtCUnsetenvFn func(name *byte) int32

var (
	rtCgoSetenvPtr   unsafe.Pointer
	rtCgoUnsetenvPtr unsafe.Pointer
)

func rtRegisterCgoEnvHooks(setFn rtCSetenvFn, unsetFn rtCUnsetenvFn) {
	if sp := *(*unsafe.Pointer)(unsafe.Pointer(&setFn)); sp != nil {
		rtAtomicStorePtr(&rtCgoSetenvPtr, sp)
	}
	if up := *(*unsafe.Pointer)(unsafe.Pointer(&unsetFn)); up != nil {
		rtAtomicStorePtr(&rtCgoUnsetenvPtr, up)
	}
}

// Lowered directly by Stage 6 (internal/lower/cgo_funcval.go) into an inline
// non-blocking C indirect call so runtime carries zero libc C.* symbols and
// zero Go indirect-call suspend edges.
//
//go:noinline
//go:nosplit
func rtCallCSetenv(fn unsafe.Pointer, name, value *byte, overwrite int32) int32 {
	_, _, _, _ = fn, name, value, overwrite
	return 0
}

//go:noinline
//go:nosplit
func rtCallCUnsetenv(fn unsafe.Pointer, name *byte) int32 {
	_, _ = fn, name
	return 0
}

func rtEnvCString(s string) []byte {
	buf := make([]byte, len(s)+1)
	if len(s) > 0 {
		memmove(unsafe.Pointer(&buf[0]), unsafe.Pointer(unsafe.StringData(s)), uintptr(len(s)))
	}
	return buf
}

func rtSyncCgoSetenv(key, value string) {
	p := rtAtomicLoadPtr(&rtCgoSetenvPtr)
	if p == nil {
		return
	}
	kb := rtEnvCString(key)
	vb := rtEnvCString(value)
	rtCallCSetenv(p, &kb[0], &vb[0], 1)
}

func rtSyncCgoUnsetenv(key string) {
	p := rtAtomicLoadPtr(&rtCgoUnsetenvPtr)
	if p == nil {
		return
	}
	kb := rtEnvCString(key)
	rtCallCUnsetenv(p, &kb[0])
}
