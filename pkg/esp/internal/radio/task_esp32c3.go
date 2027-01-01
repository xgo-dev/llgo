//go:build llgo && baremetal && (esp32c3flash || esp32s3)

package radio

import (
	"unsafe"
	_ "unsafe"
)

// The old bare-metal runtime exported llgo_current_task as getg(). The WiFi
// OSAL uses the returned pointer as an opaque per-task identity for thread
// semaphore slots and mutex ownership. The dev runtime keeps the same stable
// goroutine identity in rtCurrentGoid; expose it under the C symbol name the
// blob glue still calls.
//
//go:linkname rtCurrentGoid runtime.rtCurrentGoid
func rtCurrentGoid() uint64

//export llgo_current_task
func llgoCurrentTask() unsafe.Pointer {
	return unsafe.Pointer(uintptr(rtCurrentGoid()))
}
