//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

package vendortask

import (
	"time"
	"unsafe"
)

//go:linkname cTaskCreate C.espradio_vtask_create
func cTaskCreate(fn, param, stackLo, stackHi unsafe.Pointer) unsafe.Pointer

//go:linkname cTaskDestroy C.espradio_vtask_destroy
func cTaskDestroy(ctx unsafe.Pointer)

//go:linkname cTaskEnter C.espradio_vtask_enter
func cTaskEnter(ctx unsafe.Pointer)

//go:linkname cTaskYield C.espradio_vtask_yield
func cTaskYield(ctx unsafe.Pointer)

//go:linkname cTaskDone C.espradio_vtask_done
func cTaskDone(ctx unsafe.Pointer) int32

//go:linkname cOnStack C.espradio_vtask_on_stack
func cOnStack(ctx unsafe.Pointer) int32

//go:linkname cTaskCurrent C.espradio_vtask_current
func cTaskCurrent() unsafe.Pointer

//go:linkname cTaskSetDelay C.espradio_vtask_set_delay
func cTaskSetDelay(ctx unsafe.Pointer, ns uint64)

//go:linkname cTaskTakeDelay C.espradio_vtask_take_delay
func cTaskTakeDelay(ctx unsafe.Pointer) uint64

//go:linkname cTaskStackLo C.espradio_vtask_stack_lo
func cTaskStackLo(ctx unsafe.Pointer) uintptr

//go:linkname cTaskStackHi C.espradio_vtask_stack_hi
func cTaskStackHi(ctx unsafe.Pointer) uintptr

//go:linkname cStackAlloc C.espradio_vtask_stack_alloc
func cStackAlloc(size uint32) unsafe.Pointer

//go:linkname cStackFree C.espradio_vtask_stack_free
func cStackFree(p unsafe.Pointer, size uint32)

//go:linkname rtVendorCallbackSuspend runtime.rtVendorCallbackSuspend
func rtVendorCallbackSuspend(buf unsafe.Pointer, stackLo, stackHi uintptr) int32

//go:linkname rtVendorCallbackResume runtime.rtVendorCallbackResume
func rtVendorCallbackResume(buf unsafe.Pointer)

//go:linkname rtMarkVendorProxy runtime.rtMarkVendorProxy
func rtMarkVendorProxy()

//go:linkname rtClearVendorProxy runtime.rtClearVendorProxy
func rtClearVendorProxy()

func allocStack(size uint32) (base, top unsafe.Pointer, keep []byte) {
	if p := cStackAlloc(size); p != nil {
		return p, unsafe.Pointer(uintptr(p) + uintptr(size)), nil
	}
	raw := make([]byte, int(size)+stackAlignSize-1)
	addr := (uintptr(unsafe.Pointer(&raw[0])) + stackAlignSize - 1) &^ (stackAlignSize - 1)
	base = unsafe.Pointer(addr)
	top = unsafe.Pointer(addr + uintptr(size))
	return base, top, raw
}

func freeStack(base unsafe.Pointer, size uint32, keep []byte) {
	if keep == nil {
		cStackFree(base, size)
	}
}

// Run executes fn(param) on a dedicated stack. The calling goroutine becomes
// the scheduler proxy for this vendor task: when the C task yields, Run
// resumes on the Go stack and lets the Go scheduler run via Gosched/Sleep
// before re-entering the vendor stack. The stackless scheduler discards
// machine-stack shadow-frame pointers on suspension; vendor callback state
// is saved/restored around the context switch in Yield/Sleep.
func Run(fn, param unsafe.Pointer, stackDepth uint32) {
	if Active() {
		panic("vendortask: nested Run on a vendor stack")
	}
	rtMarkVendorProxy()
	defer rtClearVendorProxy()
	size := normalizeStackSize(stackDepth)
	base, top, keep := allocStack(size)
	if base == nil || top == nil {
		panic("vendortask: out of stack memory")
	}
	ctx := cTaskCreate(fn, param, base, top)
	if ctx == nil {
		freeStack(base, size, keep)
		panic("vendortask: create context failed")
	}
	defer cleanupRun(ctx, base, size, keep)
	for {
		cTaskEnter(ctx)
		if cTaskDone(ctx) != 0 {
			break
		}
		if d := int64(cTaskTakeDelay(ctx)); d > 0 {
			time.Sleep(time.Duration(d))
		} else {
			proxyYield()
		}
	}
}

func cleanupRun(ctx, base unsafe.Pointer, size uint32, keep []byte) {
	cTaskDestroy(ctx)
	freeStack(base, size, keep)
}

// Active reports whether execution is currently on a vendor task stack.
func Active() bool {
	return cTaskCurrent() != nil
}

// OnStack reports whether the current machine stack belongs to a vendor task.
func OnStack() bool { return Active() }

// Yield switches a running vendor task back to the Go scheduler stack. It
// returns false when called outside a vendor task or from an unrelated stack.
func Yield() bool {
	ctx := cTaskCurrent()
	if ctx == nil {
		return false
	}
	var save [256]byte
	suspended := rtVendorCallbackSuspend(unsafe.Pointer(&save[0]), cTaskStackLo(ctx), cTaskStackHi(ctx))
	cTaskYield(ctx)
	if suspended != 0 {
		rtVendorCallbackResume(unsafe.Pointer(&save[0]))
	}
	return true
}

// Sleep yields a running vendor task and suspends its Go proxy goroutine for
// ns nanoseconds before resuming the vendor stack. It returns false outside a
// vendor task.
func Sleep(ns int64) bool {
	ctx := cTaskCurrent()
	if ctx == nil {
		return false
	}
	cTaskSetDelay(ctx, uint64(ns))
	var save [256]byte
	suspended := rtVendorCallbackSuspend(unsafe.Pointer(&save[0]), cTaskStackLo(ctx), cTaskStackHi(ctx))
	cTaskYield(ctx)
	if suspended != 0 {
		rtVendorCallbackResume(unsafe.Pointer(&save[0]))
	}
	return true
}

// Supported reports whether stackful vendor tasks are available on this target.
func Supported() bool { return true }
