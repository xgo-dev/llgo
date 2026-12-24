//go:build llgo && !freestanding

package runtime

import "unsafe"

// Stage 5 (internal/coro) and Stage 6 (internal/lower) compiler-emitted ABI
// entry points. Every callable runtime.* symbol synthesized by the compiler
// pipeline is declared here with matching parameter and result shapes.

// --- TLS, Coroutine Frame & Scheduler ---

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

// --- Precise GC & Shadow Stack ---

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

// --- Exception Handling, Panic/Recover & Runtime Checks ---

//go:linkname gopanic llgo.rt.gopanic
func gopanic(e any)

//go:linkname gorecover llgo.rt.gorecover
func gorecover() any

//go:linkname ehPayloadData llgo.rt.ehPayloadData
func ehPayloadData(ex unsafe.Pointer) unsafe.Pointer

func panicAssert(rtti unsafe.Pointer, isEface bool, tab unsafe.Pointer) {
	_, _, _ = rtti, isEface, tab
	gopanic(errorString("interface conversion failed"))
}

func checkBounds(idx, length int) {
	if idx < 0 || idx >= length {
		gopanic(errorString("index out of range"))
	}
}

func checkNil(p unsafe.Pointer) {
	if p == nil {
		gopanic(errorString("invalid memory address or nil pointer dereference"))
	}
}

func checkSliceBounds(low, high, max int) {
	if low < 0 || low > high || high > max {
		gopanic(errorString("slice bounds out of range"))
	}
}

// --- Interfaces & Closures ---

type ifaceWord struct {
	tab  unsafe.Pointer
	data unsafe.Pointer
}

type efaceWord struct {
	typ  unsafe.Pointer
	data unsafe.Pointer
}

func convT(rtti, val unsafe.Pointer) unsafe.Pointer {
	if rtti == nil {
		return nil
	}
	t := (*_type)(rtti)
	var p unsafe.Pointer
	if t.PtrBytes == 0 {
		p = gcAllocNoScan(t.Size_)
	} else {
		p = gcAlloc(t.Size_, rtti)
	}
	if val != nil && t.Size_ > 0 {
		sysMemmove(p, val, t.Size_)
	}
	return p
}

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

// --- Slices & Strings ---

func makeslice(elemRTTI unsafe.Pointer, length, capacity int) unsafe.Pointer {
	if length < 0 || capacity < 0 || length > capacity {
		gopanic(errorString("makeslice: len or cap out of range"))
	}
	if capacity == 0 {
		return unsafe.Pointer(&zeroVal[0])
	}
	t := (*_type)(elemRTTI)
	total := t.Size_ * uintptr(capacity)
	if t.PtrBytes == 0 {
		return gcAllocNoScan(total)
	}
	return gcAlloc(total, elemRTTI)
}

func growslice(oldPtr unsafe.Pointer, oldLen, oldCap, addLen int, elemSize uintptr, outCap *int) unsafe.Pointer {
	need := oldLen + addLen
	if need < oldLen {
		gopanic(errorString("growslice: len out of range"))
	}
	newCap := oldCap * 2
	if newCap < need {
		newCap = need
	}
	if newCap < 4 {
		newCap = 4
	}
	total := elemSize * uintptr(newCap)
	newPtr := gcAllocNoScan(total)
	if oldLen > 0 && oldPtr != nil && elemSize > 0 {
		sysMemmove(newPtr, oldPtr, elemSize*uintptr(oldLen))
	}
	if outCap != nil {
		*outCap = newCap
	}
	return newPtr
}

func slicecopy(dstPtr unsafe.Pointer, dstLen int, srcPtr unsafe.Pointer, srcLen int, elemSize uintptr) int {
	n := dstLen
	if srcLen < n {
		n = srcLen
	}
	if n > 0 && elemSize > 0 && dstPtr != srcPtr {
		sysMemmove(dstPtr, srcPtr, elemSize*uintptr(n))
	}
	return n
}

func concatstrings(aPtr unsafe.Pointer, aLen int, bPtr unsafe.Pointer, bLen int) unsafe.Pointer {
	total := aLen + bLen
	if total <= 0 {
		return unsafe.Pointer(&zeroVal[0])
	}
	dst := gcAllocNoScan(uintptr(total))
	if aLen > 0 && aPtr != nil {
		sysMemmove(dst, aPtr, uintptr(aLen))
	}
	if bLen > 0 && bPtr != nil {
		sysMemmove(unsafe.Add(dst, aLen), bPtr, uintptr(bLen))
	}
	return dst
}

func stringtoslicebyte(sPtr unsafe.Pointer, sLen int) unsafe.Pointer {
	if sLen <= 0 {
		return unsafe.Pointer(&zeroVal[0])
	}
	dst := gcAllocNoScan(uintptr(sLen))
	if sPtr != nil {
		sysMemmove(dst, sPtr, uintptr(sLen))
	}
	return dst
}

func slicebytetostring(bPtr unsafe.Pointer, bLen int) unsafe.Pointer {
	if bLen <= 0 {
		return unsafe.Pointer(&zeroVal[0])
	}
	dst := gcAllocNoScan(uintptr(bLen))
	if bPtr != nil {
		sysMemmove(dst, bPtr, uintptr(bLen))
	}
	return dst
}

func intstring(r int64, outLen *int) unsafe.Pointer {
	var buf [4]byte
	if r < 0 || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
		r = 0xFFFD
	}
	n := 0
	switch {
	case r < 0x80:
		buf[0] = byte(r)
		n = 1
	case r < 0x800:
		buf[0] = byte(0xC0 | (r >> 6))
		buf[1] = byte(0x80 | (r & 0x3F))
		n = 2
	case r < 0x10000:
		buf[0] = byte(0xE0 | (r >> 12))
		buf[1] = byte(0x80 | ((r >> 6) & 0x3F))
		buf[2] = byte(0x80 | (r & 0x3F))
		n = 3
	default:
		buf[0] = byte(0xF0 | (r >> 18))
		buf[1] = byte(0x80 | ((r >> 12) & 0x3F))
		buf[2] = byte(0x80 | ((r >> 6) & 0x3F))
		buf[3] = byte(0x80 | (r & 0x3F))
		n = 4
	}
	dst := gcAllocNoScan(uintptr(n))
	sysMemmove(dst, unsafe.Pointer(&buf[0]), uintptr(n))
	if outLen != nil {
		*outLen = n
	}
	return dst
}

func strequalVal(xPtr unsafe.Pointer, xLen int, yPtr unsafe.Pointer, yLen int) bool {
	if xLen != yLen {
		return false
	}
	if xPtr == yPtr || xLen == 0 {
		return true
	}
	for i := 0; i < xLen; i++ {
		if *(*byte)(unsafe.Add(xPtr, i)) != *(*byte)(unsafe.Add(yPtr, i)) {
			return false
		}
	}
	return true
}

// --- Channels & Select ---

//go:linkname makechan llgo.rt.makechan
func makechan(elemRTTI unsafe.Pointer, size int) unsafe.Pointer

//go:linkname chansend llgo.rt.chansend
func chansend(ch, val unsafe.Pointer, block bool) bool

//go:linkname chanrecv llgo.rt.chanrecv
func chanrecv(ch, val unsafe.Pointer, block bool) (selected, received bool)

//go:linkname closechan llgo.rt.closechan
func closechan(ch unsafe.Pointer)

//go:linkname chanlen llgo.rt.chanlen
func chanlen(ch unsafe.Pointer) int

//go:linkname chancap llgo.rt.chancap
func chancap(ch unsafe.Pointer) int

//go:linkname selectgo llgo.rt.selectgo
func selectgo(cas0 unsafe.Pointer, ncases int) (int, bool)

// --- Print Builtins (stderr fd=2) ---

func printWriteBytes(p unsafe.Pointer, n int) {
	if n > 0 && p != nil {
		sysWriteFD(2, p, int32(n))
	}
}

func printstring(p unsafe.Pointer, n int) { printWriteBytes(p, n) }

func printsp() {
	b := byte(' ')
	printWriteBytes(unsafe.Pointer(&b), 1)
}

func printnl() {
	b := byte('\n')
	printWriteBytes(unsafe.Pointer(&b), 1)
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
	printWriteBytes(unsafe.Pointer(&buf[i]), len(buf)-i)
}

func printint(v int64) {
	if v < 0 {
		b := byte('-')
		printWriteBytes(unsafe.Pointer(&b), 1)
		printuint(uint64(-v))
		return
	}
	printuint(uint64(v))
}

func printhex(v uint64) {
	const digits = "0123456789abcdef"
	var buf [20]byte
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	} else {
		for v > 0 {
			i--
			buf[i] = digits[v&0xF]
			v >>= 4
		}
	}
	i -= 2
	buf[i] = '0'
	buf[i+1] = 'x'
	printWriteBytes(unsafe.Pointer(&buf[i]), len(buf)-i)
}

func printpointer(p unsafe.Pointer) { printhex(uint64(uintptr(p))) }

//go:linkname printfloat llgo.rt.printfloat
func printfloat(v float64)

func printslice(p unsafe.Pointer, length, capacity int) {
	lbr := byte('[')
	slash := byte('/')
	rbr := byte(']')
	printWriteBytes(unsafe.Pointer(&lbr), 1)
	printint(int64(length))
	printWriteBytes(unsafe.Pointer(&slash), 1)
	printint(int64(capacity))
	printWriteBytes(unsafe.Pointer(&rbr), 1)
	printpointer(p)
}

func printeface(typ, data unsafe.Pointer) {
	lp := byte('(')
	comma := byte(',')
	rp := byte(')')
	printWriteBytes(unsafe.Pointer(&lp), 1)
	printpointer(typ)
	printWriteBytes(unsafe.Pointer(&comma), 1)
	printpointer(data)
	printWriteBytes(unsafe.Pointer(&rp), 1)
}
