//go:build !llgo

package dyncall

import "unsafe"

// Supported reports whether the active runtime provides LLGo dynamic
// reflection offset and interface-method primitives.
const Supported = false

// AddReflectOff requires the LLGo runtime and panics with ErrUnsupported when
// built with non-LLGo toolchains.
func AddReflectOff(ptr unsafe.Pointer) int32 {
	_ = ptr
	panic(ErrUnsupported)
}

// ResolveReflectOff requires the LLGo runtime and panics with ErrUnsupported
// when built with non-LLGo toolchains.
func ResolveReflectOff(base unsafe.Pointer, off int32) unsafe.Pointer {
	_, _ = base, off
	panic(ErrUnsupported)
}

// AddDynamicMethodOff requires the LLGo runtime and panics with ErrUnsupported
// when built with non-LLGo toolchains.
func AddDynamicMethodOff(fn any) int32 {
	_ = fn
	panic(ErrUnsupported)
}
