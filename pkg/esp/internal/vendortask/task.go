//go:build llgo && baremetal && (esp32c3 || esp32s31)

package vendortask

import (
	"runtime"
	"time"
	"unsafe"
)

type task struct {
	ctx     unsafe.Pointer
	base    unsafe.Pointer
	keep    []byte
	size    uint32
	delayNs int64
}

var current *task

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

//go:linkname cStackAlloc C.espradio_vtask_stack_alloc
func cStackAlloc(size uint32) unsafe.Pointer

//go:linkname cStackFree C.espradio_vtask_stack_free
func cStackFree(p unsafe.Pointer, size uint32)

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
// resumes on the Go stack and can suspend via runtime.Gosched or time.Sleep;
// entering again resumes the C stack at the yield point.
func Run(fn, param unsafe.Pointer, stackDepth uint32) {
	if current != nil {
		panic("vendortask: nested Run on a vendor stack")
	}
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
	t := &task{ctx: ctx, base: base, keep: keep, size: size}
	prev := current
	defer cleanupRun(prev, ctx, base, size, keep)
	for {
		current = t
		cTaskEnter(ctx)
		current = nil
		if cTaskDone(ctx) != 0 {
			break
		}
		if d := t.delayNs; d > 0 {
			t.delayNs = 0
			time.Sleep(time.Duration(d))
		} else {
			runtime.Gosched()
		}
	}
}

func cleanupRun(prev *task, ctx, base unsafe.Pointer, size uint32, keep []byte) {
	current = prev
	cTaskDestroy(ctx)
	freeStack(base, size, keep)
}

// Active reports whether execution is currently on a vendor task stack.
func Active() bool {
	t := current
	return t != nil && cOnStack(t.ctx) != 0
}

// OnStack reports whether the current machine stack belongs to a vendor task.
func OnStack() bool { return Active() }

// Yield switches a running vendor task back to the Go scheduler stack. It
// returns false when called outside a vendor task or from an unrelated stack.
func Yield() bool {
	t := current
	if t == nil || cOnStack(t.ctx) == 0 {
		return false
	}
	cTaskYield(t.ctx)
	return true
}

// Sleep yields a running vendor task and suspends its Go proxy goroutine for
// ns nanoseconds before resuming the vendor stack. It returns false outside a
// vendor task.
func Sleep(ns int64) bool {
	t := current
	if t == nil || cOnStack(t.ctx) == 0 {
		return false
	}
	t.delayNs = ns
	cTaskYield(t.ctx)
	return true
}
