//go:build llgo && freestanding

// Freestanding zero-dependency runtime overlay for WebAssembly (wasip1/js)
// and bare-metal embedded targets. Provides all Stage 5/6 compiler ABI
// symbols without importing heavy OS stdlib packages.
package runtime

import "unsafe"

const Compiler = "gc"

func Version() string      { return defaultGoVersion }
func GOROOT() string       { return defaultGOROOT }
func NumCPU() int          { return 1 }
func GOMAXPROCS(n int) int { _ = n; return 1 }
func NumGoroutine() int    { return 1 }
func Breakpoint()          {}
func LockOSThread()        {}
func UnlockOSThread()      {}

func GC()      { fsGCCollect() }
func Gosched() { fsYield() }
func Goexit()  { fsGoexit() }

//go:noinline
func KeepAlive(x any) {
	if x != nil {
		words := (*[2]unsafe.Pointer)(unsafe.Pointer(&x))
		keepAlive(words[1])
	}
}

func SetFinalizer(obj any, finalizer any) { _, _ = obj, finalizer }

// --- Freestanding low-level substrate ---

//go:linkname fsGCCollect llgo.rt.gcCollect
func fsGCCollect()

//go:linkname fsYield llgo.rt.gosched
func fsYield()

//go:linkname fsGoexit llgo.rt.goexit
func fsGoexit()

//go:linkname fsMemmove llgo.rt.memmove
func fsMemmove(dst, src unsafe.Pointer, size uintptr)

//go:linkname fsWriteFD llgo.rt.writeFD
func fsWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32

//go:linkname fsNanotime llgo.rt.nanotime
func fsNanotime() int64

//go:linkname fsExit llgo.rt.exit
func fsExit(code int32)

// --- Stage 5/6 Compiler ABI symbols ---

//go:linkname tlsPtr llgo.rt.tlsPtr
func tlsPtr() unsafe.Pointer

//go:linkname coroAllocFrame llgo.rt.coroAllocFrame
func coroAllocFrame(size uintptr) unsafe.Pointer

//go:linkname coroFreeFrame llgo.rt.coroFreeFrame
func coroFreeFrame(frame unsafe.Pointer)

//go:linkname coroSuspend llgo.rt.coroSuspend
func coroSuspend(tls, frame unsafe.Pointer)

//go:linkname newproc llgo.rt.newproc
func newproc(fn, args unsafe.Pointer)

//go:linkname preemptCheck llgo.rt.preemptCheck
func preemptCheck(tls unsafe.Pointer)

//go:linkname exitsyscall llgo.rt.exitSyscall
func exitsyscall(tls, m unsafe.Pointer)

//go:linkname gcAlloc llgo.rt.gcAlloc
func gcAlloc(size uintptr, rtti unsafe.Pointer) unsafe.Pointer

//go:linkname gcAllocNoScan llgo.rt.gcAllocNoScan
func gcAllocNoScan(size uintptr) unsafe.Pointer

//go:linkname gcPush llgo.rt.gcPush
func gcPush(tls, frame unsafe.Pointer)

//go:linkname gcPush1 llgo.rt.gcPush1
func gcPush1(tls, frame unsafe.Pointer)

//go:linkname gcPush2 llgo.rt.gcPush2
func gcPush2(tls, frame unsafe.Pointer)

//go:linkname gcPush3 llgo.rt.gcPush3
func gcPush3(tls, frame unsafe.Pointer)

//go:linkname gcPush4 llgo.rt.gcPush4
func gcPush4(tls, frame unsafe.Pointer)

//go:linkname gcPushN llgo.rt.gcPushN
func gcPushN(tls, frame unsafe.Pointer)

//go:linkname gcPop llgo.rt.gcPop
func gcPop(tls, frame unsafe.Pointer)

//go:linkname gcWriteBarrier llgo.rt.gcWriteBarrier
func gcWriteBarrier(tls, dst, val unsafe.Pointer)

//go:linkname gcWriteBarrierRange llgo.rt.gcWriteBarrierRange
func gcWriteBarrierRange(tls, dst unsafe.Pointer, size uintptr)

//go:noinline
func keepAlive(p unsafe.Pointer) { _ = p }

//go:linkname gopanic llgo.rt.gopanic
func gopanic(e any)

//go:linkname gorecover llgo.rt.gorecover
func gorecover() any

//go:linkname ehPayloadData llgo.rt.ehPayloadData
func ehPayloadData(ex unsafe.Pointer) unsafe.Pointer

func panicAssert(rtti unsafe.Pointer, isEface bool, tab unsafe.Pointer) {
	_, _, _ = rtti, isEface, tab
	gopanic("interface conversion failed")
}

func checkBounds(idx, length int) {
	if idx < 0 || idx >= length {
		gopanic("index out of range")
	}
}

func checkNil(p unsafe.Pointer) {
	if p == nil {
		gopanic("nil pointer dereference")
	}
}

func checkSliceBounds(low, high, max int) {
	if low < 0 || low > high || high > max {
		gopanic("slice bounds out of range")
	}
}

//go:linkname convT llgo.rt.convT
func convT(rtti, val unsafe.Pointer) unsafe.Pointer

//go:linkname assertI2ITab llgo.rt.assertI2ITab
func assertI2ITab(targetIface, srcTab unsafe.Pointer) unsafe.Pointer

//go:linkname assertI2TCheck llgo.rt.assertI2TCheck
func assertI2TCheck(rtti unsafe.Pointer, isEface bool, tab unsafe.Pointer) bool

//go:linkname itabType llgo.rt.itabType
func itabType(tab unsafe.Pointer) unsafe.Pointer

//go:linkname interequalVal llgo.rt.interequalVal
func interequalVal(xTab, xData, yTab, yData unsafe.Pointer) bool

//go:linkname nilinterequalVal llgo.rt.nilinterequalVal
func nilinterequalVal(xTyp, xData, yTyp, yData unsafe.Pointer) bool

//go:linkname makeClosure llgo.rt.makeClosure
func makeClosure(fnAddr unsafe.Pointer, envSize uintptr) unsafe.Pointer

//go:linkname getClosureCtx llgo.rt.getClosureCtx
func getClosureCtx() unsafe.Pointer

//go:linkname setClosureCtx llgo.rt.setClosureCtx
func setClosureCtx(fnVal unsafe.Pointer)

//go:linkname makeslice llgo.rt.makeslice
func makeslice(elemRTTI unsafe.Pointer, length, capacity int) unsafe.Pointer

//go:linkname growslice llgo.rt.growslice
func growslice(oldPtr unsafe.Pointer, oldLen, oldCap, addLen int, elemSize uintptr, outCap *int) unsafe.Pointer

func slicecopy(dstPtr unsafe.Pointer, dstLen int, srcPtr unsafe.Pointer, srcLen int, elemSize uintptr) int {
	n := dstLen
	if srcLen < n {
		n = srcLen
	}
	if n > 0 && elemSize > 0 && dstPtr != srcPtr {
		fsMemmove(dstPtr, srcPtr, elemSize*uintptr(n))
	}
	return n
}

func concatstrings(aPtr unsafe.Pointer, aLen int, bPtr unsafe.Pointer, bLen int) unsafe.Pointer {
	total := aLen + bLen
	if total <= 0 {
		return nil
	}
	dst := gcAllocNoScan(uintptr(total))
	if aLen > 0 && aPtr != nil {
		fsMemmove(dst, aPtr, uintptr(aLen))
	}
	if bLen > 0 && bPtr != nil {
		fsMemmove(unsafe.Add(dst, aLen), bPtr, uintptr(bLen))
	}
	return dst
}

func stringtoslicebyte(sPtr unsafe.Pointer, sLen int) unsafe.Pointer {
	if sLen <= 0 {
		return nil
	}
	dst := gcAllocNoScan(uintptr(sLen))
	if sPtr != nil {
		fsMemmove(dst, sPtr, uintptr(sLen))
	}
	return dst
}

func slicebytetostring(bPtr unsafe.Pointer, bLen int) unsafe.Pointer {
	return stringtoslicebyte(bPtr, bLen)
}

//go:linkname intstring llgo.rt.intstring
func intstring(r int64, outLen *int) unsafe.Pointer

func strequalVal(xPtr unsafe.Pointer, xLen int, yPtr unsafe.Pointer, yLen int) bool {
	if xLen != yLen {
		return false
	}
	for i := 0; i < xLen; i++ {
		if *(*byte)(unsafe.Add(xPtr, i)) != *(*byte)(unsafe.Add(yPtr, i)) {
			return false
		}
	}
	return true
}

func decoderune(s string, k int) (r rune, pos int) {
	if k >= len(s) {
		return 0xFFFD, k
	}
	c := s[k]
	if c < 0x80 {
		return rune(c), k + 1
	}
	return 0xFFFD, k + 1
}

//go:linkname makemap llgo.rt.makemap
func makemap(t unsafe.Pointer, hint int, m unsafe.Pointer) unsafe.Pointer

//go:linkname mapaccess llgo.rt.mapaccess
func mapaccess(t, m, key unsafe.Pointer) (unsafe.Pointer, bool)

//go:linkname mapassign llgo.rt.mapassign
func mapassign(t, m, key unsafe.Pointer) unsafe.Pointer

//go:linkname mapdelete llgo.rt.mapdelete
func mapdelete(t, m, key unsafe.Pointer)

//go:linkname mapclear llgo.rt.mapclear
func mapclear(t, m unsafe.Pointer)

//go:linkname maplen llgo.rt.maplen
func maplen(m unsafe.Pointer) int

//go:linkname mapiterinit llgo.rt.mapiterinit
func mapiterinit(t, m, it unsafe.Pointer)

//go:linkname mapiternext llgo.rt.mapiternext
func mapiternext(it unsafe.Pointer)

//go:linkname makechan llgo.rt.makechan
func makechan(elemRTTI unsafe.Pointer, size int) unsafe.Pointer

//go:linkname chansend llgo.rt.chansend
func chansend(ch, val unsafe.Pointer, block bool) bool

//go:linkname chanrecv llgo.rt.chanrecv
func chanrecv(ch, val unsafe.Pointer, block bool) (bool, bool)

//go:linkname closechan llgo.rt.closechan
func closechan(ch unsafe.Pointer)

//go:linkname chanlen llgo.rt.chanlen
func chanlen(ch unsafe.Pointer) int

//go:linkname chancap llgo.rt.chancap
func chancap(ch unsafe.Pointer) int

//go:linkname selectgo llgo.rt.selectgo
func selectgo(cas0 unsafe.Pointer, ncases int) (int, bool)

func printstring(p unsafe.Pointer, n int) {
	if n > 0 && p != nil {
		fsWriteFD(2, p, int32(n))
	}
}

func printsp() {
	b := byte(' ')
	fsWriteFD(2, unsafe.Pointer(&b), 1)
}

func printnl() {
	b := byte('\n')
	fsWriteFD(2, unsafe.Pointer(&b), 1)
}

func printbool(v bool) {
	if v {
		s := "true"
		printstring(unsafe.Pointer(unsafe.StringData(s)), len(s))
	} else {
		s := "false"
		printstring(unsafe.Pointer(unsafe.StringData(s)), len(s))
	}
}

func printuint(v uint64) {
	var buf [24]byte
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	} else {
		for v > 0 {
			i--
			buf[i] = byte('0' + v%10)
			v /= 10
		}
	}
	printstring(unsafe.Pointer(&buf[i]), len(buf)-i)
}

func printint(v int64) {
	if v < 0 {
		b := byte('-')
		fsWriteFD(2, unsafe.Pointer(&b), 1)
		printuint(uint64(-v))
		return
	}
	printuint(uint64(v))
}

//go:linkname printfloat llgo.rt.printfloat
func printfloat(v float64)

//go:linkname printpointer llgo.rt.printpointer
func printpointer(p unsafe.Pointer)

//go:linkname printslice llgo.rt.printslice
func printslice(p unsafe.Pointer, length, capacity int)

//go:linkname printeface llgo.rt.printeface
func printeface(typ, data unsafe.Pointer)

//go:linkname fsTimeNano time.runtimeNano
func fsTimeNano() int64 { return fsNanotime() }

//go:linkname fsSyscallExit syscall.Exit
func fsSyscallExit(code int) { fsExit(int32(code)) }
