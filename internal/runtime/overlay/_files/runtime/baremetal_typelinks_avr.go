//go:build llgo && freestanding && embedded && avr

package runtime

import "unsafe"

// AVR (2 KiB SRAM) excludes typelinks.go so runtime.$typelinks does not pin
// every package RTTI descriptor into RAM. Provide minimal reflect linkname
// stubs so code referencing reflect still links without typelink retention.

//go:linkname avrReflectCompiledTypelinks reflect.compiledTypelinks
func avrReflectCompiledTypelinks() ([]unsafe.Pointer, [][]unsafe.Pointer) { return nil, nil }

//go:linkname avrReflectTypelinks reflect.typelinks
func avrReflectTypelinks() ([]unsafe.Pointer, [][]int32) { return nil, nil }

//go:linkname avrReflectResolveNameOff reflect.resolveNameOff
func avrReflectResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(ptrInModule, off)
}

//go:linkname avrReflectResolveTypeOff reflect.resolveTypeOff
func avrReflectResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname avrReflectResolveTextOff reflect.resolveTextOff
func avrReflectResolveTextOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname avrReflectAddReflectOff reflect.addReflectOff
func avrReflectAddReflectOff(ptr unsafe.Pointer) int32 { return rtReflectAddOff(ptr) }
