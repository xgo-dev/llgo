//go:build llgo && windows && !freestanding

package runtime

import "unsafe"

// Windows syscall / stdlib runtime hooks using direct kernel32.dll stdcall
// bindings (zero CRT / zero extra import libraries).

const (
	winDuplicateSameAccess = uint32(0x00000002)
	winErrInvalidParam     = uintptr(87)
)

var (
	winSysDirBuf       [261]byte // MAX_PATH (260) + trailing backslash
	winSysDirLen       uintptr
	winBootFV          struct{ fn uintptr }
	winBootPtr         unsafe.Pointer
	winKernel32DLLName = [13]byte{'k', 'e', 'r', 'n', 'e', 'l', '3', '2', '.', 'd', 'l', 'l', 0}
)

//go:linkname winCanUseLongPaths internal/syscall/windows.CanUseLongPaths
var winCanUseLongPaths bool

//go:noescape
//llgo:nonblocking
//go:linkname winGetModuleHandleA stdcall.GetModuleHandleA
func winGetModuleHandleA(name unsafe.Pointer) uintptr

//go:noescape
//llgo:nonblocking
//go:linkname winGetProcAddress stdcall.GetProcAddress
func winGetProcAddress(mod uintptr, name unsafe.Pointer) unsafe.Pointer

//go:noescape
//llgo:nonblocking
//go:linkname winLoadLibraryExW stdcall.LoadLibraryExW
func winLoadLibraryExW(name unsafe.Pointer, file uintptr, flags uint32) uintptr

//go:noescape
//llgo:nonblocking
//go:linkname winGetSystemDirectoryA stdcall.GetSystemDirectoryA
func winGetSystemDirectoryA(buf unsafe.Pointer, size uint32) uint32

//llgo:nonblocking
//go:linkname winIsProcessorFeaturePresent stdcall.IsProcessorFeaturePresent
func winIsProcessorFeaturePresent(feature uint32) int32

//llgo:nonblocking
//go:linkname winGetCurrentProcess stdcall.GetCurrentProcess
func winGetCurrentProcess() uintptr

//llgo:nonblocking
//go:linkname winGetCurrentThread stdcall.GetCurrentThread
func winGetCurrentThread() uintptr

//go:noescape
//llgo:nonblocking
//go:linkname winDuplicateHandle stdcall.DuplicateHandle
func winDuplicateHandle(srcProc, srcHandle, dstProc uintptr, dstHandle *uintptr, access uint32, inherit int32, options uint32) int32

func init() {
	rtInitMainThread()

	// Register the main OS thread handle so the Windows CPU profiler can sample it.
	var mainH uintptr
	proc := winGetCurrentProcess()
	if winDuplicateHandle(proc, winGetCurrentThread(), proc, &mainH, 0, 0, winDuplicateSameAccess) != 0 && mainH != 0 {
		if !winRegisterThreadHandle(mainH) {
			_ = winCloseHandle(mainH)
		}
	}

	// Cache the Windows system directory once during single-threaded startup.
	n := winGetSystemDirectoryA(unsafe.Pointer(&winSysDirBuf[0]), uint32(len(winSysDirBuf)-1))
	if n > 0 && int(n) < len(winSysDirBuf) {
		winSysDirBuf[n] = '\\'
		winSysDirLen = uintptr(n) + 1
	}

	winInitSyscallDLLHooks()
	winInitEH()
}

//go:linkname winGetSystemDirectory internal/syscall/windows.GetSystemDirectory
func winGetSystemDirectory() string {
	if winSysDirLen == 0 {
		return `C:\Windows\System32\`
	}
	return unsafe.String(&winSysDirBuf[0], winSysDirLen)
}

//go:linkname winQueryPerformanceCounterHook internal/syscall/windows.QueryPerformanceCounter
//go:nosplit
func winQueryPerformanceCounterHook() int64 {
	var counter int64
	winQueryPerfCounter(&counter)
	return counter
}

//go:linkname winQueryPerformanceFrequencyHook internal/syscall/windows.QueryPerformanceFrequency
//go:nosplit
func winQueryPerformanceFrequencyHook() int64 {
	var freq int64
	winQueryPerfFreq(&freq)
	return freq
}

//go:linkname winIsProcessorFeaturePresentHook internal/cpu.isProcessorFeaturePresent
//go:nosplit
func winIsProcessorFeaturePresentHook(processorFeature uint32) bool {
	return winIsProcessorFeaturePresent(processorFeature) != 0
}

//go:linkname winSyscallCompileCallback syscall.compileCallback
func winSyscallCompileCallback(fn any, cleanstack bool) uintptr {
	_, _ = fn, cleanstack
	rtRuntimeErrorPanic("syscall.NewCallback is not yet supported on llgo windows")
	return 0
}

//go:linkname winSyscallN syscall.syscalln
//go:nosplit
func winSyscallN(fn, n uintptr, args ...uintptr) (r1, r2, err uintptr) {
	if fn == 0 {
		return 0, 0, winErrInvalidParam
	}
	if n > uintptr(len(args)) {
		n = uintptr(len(args))
	}
	var a [20]uintptr
	if n > uintptr(len(a)) {
		return 0, 0, winErrInvalidParam
	}
	for i := uintptr(0); i < n; i++ {
		a[i] = args[i]
	}
	entersyscall()
	winSetLastError(0)
	r1 = winSyscallCallN(fn, n, &a)
	err = uintptr(winGetLastError())
	exitsyscall()
	return r1, 0, err
}
