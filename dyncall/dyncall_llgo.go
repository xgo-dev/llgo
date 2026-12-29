//go:build llgo

package dyncall

import "unsafe"

// Supported reports whether the active runtime provides LLGo dynamic
// reflection offset and interface-method primitives.
const Supported = true

//go:linkname rtReflectAddOff runtime.rtReflectAddOff
func rtReflectAddOff(ptr unsafe.Pointer) int32

//go:linkname rtReflectResolveOff runtime.rtReflectResolveOff
func rtReflectResolveOff(base unsafe.Pointer, off int32) unsafe.Pointer

//go:linkname rtReflectAddDynamicMethodOff runtime.rtReflectAddDynamicMethodOff
func rtReflectAddDynamicMethodOff(fn any) int32

// AddReflectOff registers ptr in the runtime's dynamically grown, GC-rooted
// reflect offset table and returns a tagged int32 offset. It returns 0 if
// ptr is nil.
func AddReflectOff(ptr unsafe.Pointer) int32 {
	return rtReflectAddOff(ptr)
}

// ResolveReflectOff resolves a static base-relative offset or a dynamic offset
// returned by AddReflectOff or AddDynamicMethodOff. It returns nil if off is 0.
func ResolveReflectOff(base unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(base, off)
}

// AddDynamicMethodOff registers a non-nil Go function closure (such as a
// reflect.MakeFunc value) in the runtime's GC-rooted dynamic method registry
// and returns a tagged abi.TextOff for abi.Method.Ifn / abi.Method.Tfn.
// It returns 0 if fn is nil or not a non-nil function value.
func AddDynamicMethodOff(fn any) int32 {
	return rtReflectAddDynamicMethodOff(fn)
}
