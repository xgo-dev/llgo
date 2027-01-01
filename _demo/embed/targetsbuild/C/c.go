package C

import _ "unsafe"

//go:linkname XhandleHardFault C.handleHardFault
func XhandleHardFault() {

}

//go:linkname Reset_Handler C.Reset_Handler
func Reset_Handler() {

}

//go:linkname XhandleInterrupt C.handleInterrupt
func XhandleInterrupt() {

}

type dyn64 struct {
	// Fields for dynamic loader
}

// For nintendo switch
//
//go:linkname X__dynamic_loader C.__dynamic_loader
func X__dynamic_loader(base uintptr, dyn *dyn64) {
}
