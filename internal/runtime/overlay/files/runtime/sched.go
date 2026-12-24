//go:build llgo

package runtime

import "unsafe"

// Pure-Go TLS, GC shadow stack, closure context, and cooperative scheduler
// primitives matching the exact runtime.tlsState hot prefix lowered by
// Stage 5 (internal/coro) and Stage 6 (internal/lower).

type shadowFrame struct {
	prev    *shadowFrame
	nslots  uint32
	nranges uint32
}

type mState struct {
	cState int32
}

// tlsState matches runtime.tlsState hot prefix:
//
//	gcFrame @0, suspFrame @wordSize, m @2*wordSize, curG @3*wordSize, closureCtx @4*wordSize.
type tlsState struct {
	gcFrame    *shadowFrame
	suspFrame  unsafe.Pointer
	m          *mState
	curG       unsafe.Pointer
	closureCtx unsafe.Pointer
}

//llgointernal:tls
var gTLSM mState

//llgointernal:tls
var gTLS tlsState

var (
	rtMaxProcs     int = 1
	rtNumG         int = 1
	rtLockedThread int
)

//go:nosplit
func tlsPtr() unsafe.Pointer {
	if gTLS.m == nil {
		gTLS.m = &gTLSM
	}
	return unsafe.Pointer(&gTLS)
}

//go:nosplit
func gcPush(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPush1(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.nslots = 1
	f.nranges = 0
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPush2(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.nslots = 2
	f.nranges = 0
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPush3(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.nslots = 3
	f.nranges = 0
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPush4(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.nslots = 4
	f.nranges = 0
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPushN(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPop(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	t.gcFrame = f.prev
}

//go:nosplit
func gcWriteBarrier(tls, dst, val unsafe.Pointer) {
	_, _, _ = tls, dst, val
}

//go:nosplit
func gcWriteBarrierRange(tls, dst unsafe.Pointer, size uintptr) {
	_, _, _ = tls, dst, size
}

//go:noinline
//go:nosplit
func keepAlive(p unsafe.Pointer) { _ = p }

//go:nosplit
func makeClosure(fnAddr unsafe.Pointer, envSize uintptr) unsafe.Pointer {
	ptrSize := unsafe.Sizeof(uintptr(0))
	if envSize < ptrSize {
		envSize = ptrSize
	}
	p := rtAllocZeroed(envSize)
	*(*unsafe.Pointer)(p) = fnAddr
	return p
}

//go:nosplit
func setClosureCtx(fnVal unsafe.Pointer) {
	gTLS.closureCtx = fnVal
}

//go:nosplit
func getClosureCtx() unsafe.Pointer {
	return gTLS.closureCtx
}

//go:nosplit
func entersyscall() {
	if gTLS.m == nil {
		gTLS.m = &gTLSM
	}
	gTLS.m.cState = 1
}

//go:nosplit
func exitsyscall(tls, m unsafe.Pointer) {
	_ = tls
	if m != nil {
		(*mState)(m).cState = 0
	}
}

//go:nosplit
func preemptCheck() {}

func coroSuspend(state int32, frame unsafe.Pointer) {
	_, _ = state, frame
}

func newproc(fn, args unsafe.Pointer) {
	_, _ = fn, args
}

// --- Public runtime scheduler controls ---

func GC()           {}
func Gosched()      { osYield() }
func Goexit()       { osExit(0) }
func Breakpoint()   {}
func LockOSThread() { rtLockedThread++ }
func UnlockOSThread() {
	if rtLockedThread > 0 {
		rtLockedThread--
	}
}

func NumCPU() int {
	if n := osNumCPU(); n > 0 {
		return n
	}
	return 1
}

func GOMAXPROCS(n int) int {
	prev := rtMaxProcs
	if prev < 1 {
		prev = osNumCPU()
		if prev < 1 {
			prev = 1
		}
		rtMaxProcs = prev
	}
	if n >= 1 {
		rtMaxProcs = n
	}
	return prev
}

func NumGoroutine() int {
	if rtNumG < 1 {
		return 1
	}
	return rtNumG
}

//go:noinline
func KeepAlive(x any) {
	if x != nil {
		words := (*[2]unsafe.Pointer)(unsafe.Pointer(&x))
		keepAlive(words[1])
	}
}

func SetFinalizer(obj any, finalizer any) {
	_, _ = obj, finalizer
}

// Coroutine primitives pulled by stdlib iter.Pull.
type coro struct {
	fn func(*coro)
}

func newcoro(f func(*coro)) *coro {
	return &coro{fn: f}
}

func coroswitch(c *coro) {
	if c != nil && c.fn != nil {
		f := c.fn
		c.fn = nil
		f(c)
	}
}
