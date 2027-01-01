//go:build llgo && !freestanding && darwin

package runtime

import "unsafe"

// Darwin libSystem.B.dylib POSIX signal and ITIMER_PROF primitives.

const (
	osSigSARestart int32 = 0x0002
	osSigSASiginfo int32 = 0x0040

	osSigDarwinFGetFL    int32 = 3
	osSigDarwinFSetFL    int32 = 4
	osSigDarwinONonblock int32 = 0x0004
	osSigDarwinFSetFD    int32 = 2
	osSigDarwinFDCloexec int32 = 1
	osSigDarwinUnblock   int32 = 2
)

type darwinSigactionT struct {
	handler uintptr
	mask    uint32
	flags   int32
}

type darwinItimervalT struct {
	intervalSec  int64
	intervalUsec int32
	_pad0        int32
	valueSec     int64
	valueUsec    int32
	_pad1        int32
}

//go:noescape
//llgo:nonblocking
//go:linkname darwinSigaction C.sigaction
func darwinSigaction(sig int32, act, oldact unsafe.Pointer) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinPipe C.pipe
func darwinPipe(fds *int32) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinRead C.read
func darwinRead(fd int32, buf unsafe.Pointer, n uintptr) int

//llgo:nonblocking
//go:linkname darwinClose C.close
func darwinClose(fd int32) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinSetitimer C.setitimer
func darwinSetitimer(which int32, newVal, oldVal unsafe.Pointer) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinPthreadSigmask C.pthread_sigmask
func darwinPthreadSigmask(how int32, set, oset unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname darwinRaise C.raise
func darwinRaise(sig int32) int32

//go:nosplit
func osSigActionGetHandler(buf *rtSigActionBuf) uintptr {
	return (*darwinSigactionT)(unsafe.Pointer(buf)).handler
}

//go:nosplit
func osSigActionMake(buf *rtSigActionBuf, handler uintptr, flags int32) {
	memclrNoHeapPointers(unsafe.Pointer(buf), unsafe.Sizeof(rtSigActionBuf{}))
	a := (*darwinSigactionT)(unsafe.Pointer(buf))
	a.handler = handler
	a.flags = flags
}

//go:nosplit
func osSigaction(sig int32, act, oldact *rtSigActionBuf) int32 {
	return darwinSigaction(sig, unsafe.Pointer(act), unsafe.Pointer(oldact))
}

//go:nosplit
func osSigPipe(fds *[2]int32) int32 {
	if darwinPipe(&fds[0]) != 0 {
		return -1
	}
	for i := 0; i < 2; i++ {
		fd := *(*int32)(unsafe.Add(unsafe.Pointer(&fds[0]), uintptr(i)*4))
		_, _ = osFcntl(fd, osSigDarwinFSetFD, osSigDarwinFDCloexec)
		if fl, err := osFcntl(fd, osSigDarwinFGetFL, 0); err == 0 {
			_, _ = osFcntl(fd, osSigDarwinFSetFL, fl|osSigDarwinONonblock)
		}
	}
	return 0
}

//go:nosplit
func osSigRead(fd int32, buf unsafe.Pointer, n uintptr) int {
	return darwinRead(fd, buf, n)
}

//go:nosplit
func osSigClose(fd int32) int32 {
	return darwinClose(fd)
}

//go:nosplit
//go:norace
func osSigUnblockAndRaise(sig int32) {
	if sig >= 1 && sig <= 32 {
		mask := uint32(1) << uint(sig-1)
		_ = darwinPthreadSigmask(osSigDarwinUnblock, unsafe.Pointer(&mask), nil)
	}
	_ = darwinRaise(sig)
}

func osSetItimerProf(usec int) {
	sec := int64(usec / 1_000_000)
	rem := int32(usec % 1_000_000)
	it := darwinItimervalT{
		intervalSec:  sec,
		intervalUsec: rem,
		valueSec:     sec,
		valueUsec:    rem,
	}
	_ = darwinSetitimer(2, unsafe.Pointer(&it), nil)
}
