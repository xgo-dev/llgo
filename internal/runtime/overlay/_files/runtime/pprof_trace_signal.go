//go:build llgo && !freestanding

package runtime

import (
	"internal/profilerecord"
	"unsafe"
)

// Exported profiling and tracing API plus cross-package //go:linkname hooks
// for unmodified GOROOT testing, runtime/pprof, runtime/trace, os/signal, and
// runtime/debug packages (Go 1.24+).

// MemProfileRate controls memory profiling sampling rate (bytes per sample).
var MemProfileRate int = 512 * 1024

var (
	rtBlockProfileRate     int
	rtMutexProfileFraction int
	rtCPUProfileRate       int

	rtTraceActive     bool
	rtTraceHeaderSent bool

	rtCrashFD    = ^uintptr(0)
	rtMaxStack   = 1 << 30
	rtMaxThreads = 10000
)

func init() {
	if v, ok := rtLookupEnv("GOGC"); ok {
		gcInitPercentFromEnv(v)
	}
	if v, ok := rtLookupEnv("GOMEMLIMIT"); ok {
		gcInitMemLimitFromEnv(v)
	}
}

// StackRecord describes a single execution stack.
type StackRecord struct {
	Stack0 [32]uintptr
}

// Stack returns the stack trace associated with the record, a prefix of r.Stack0.
func (r *StackRecord) Stack() []uintptr {
	for i, v := range r.Stack0 {
		if v == 0 {
			return r.Stack0[0:i]
		}
	}
	return r.Stack0[0:]
}

// MemProfileRecord describes live objects allocated by a particular call sequence.
type MemProfileRecord struct {
	AllocBytes, FreeBytes     int64
	AllocObjects, FreeObjects int64
	Stack0                    [32]uintptr
}

// InUseBytes returns the number of bytes in use (AllocBytes - FreeBytes).
func (r *MemProfileRecord) InUseBytes() int64 { return r.AllocBytes - r.FreeBytes }

// InUseObjects returns the number of objects in use (AllocObjects - FreeObjects).
func (r *MemProfileRecord) InUseObjects() int64 { return r.AllocObjects - r.FreeObjects }

// Stack returns the stack trace associated with the record, a prefix of r.Stack0.
func (r *MemProfileRecord) Stack() []uintptr {
	for i, v := range r.Stack0 {
		if v == 0 {
			return r.Stack0[0:i]
		}
	}
	return r.Stack0[0:]
}

// BlockProfileRecord describes blocking events originated at a particular call sequence.
type BlockProfileRecord struct {
	Count  int64
	Cycles int64
	StackRecord
}

func SetBlockProfileRate(rate int) {
	if rate < 0 {
		rate = 0
	}
	rtBlockProfileRate = rate
}

func SetMutexProfileFraction(rate int) int {
	prev := rtMutexProfileFraction
	if rate >= 0 {
		rtMutexProfileFraction = rate
	}
	return prev
}

func SetCPUProfileRate(hz int) {
	rtSetCPUProfileRate(hz)
}

func CPUProfile() []byte {
	return nil
}

func MemProfile(p []MemProfileRecord, inuseZero bool) (n int, ok bool) {
	return rtMemProfile(p, inuseZero)
}

func BlockProfile(p []BlockProfileRecord) (n int, ok bool) {
	_ = p
	return 0, true
}

func MutexProfile(p []BlockProfileRecord) (n int, ok bool) {
	_ = p
	return 0, true
}

func ThreadCreateProfile(p []StackRecord) (n int, ok bool) {
	_ = p
	return 0, true
}

func GoroutineProfile(p []StackRecord) (n int, ok bool) {
	_ = p
	return 0, true
}

// --- Execution tracer (runtime + runtime/trace hooks) ---

func StartTrace() error {
	return rtStartTrace()
}

//go:nosplit
func StopTrace() {
	rtStopTrace()
}

//go:nosplit
func ReadTrace() []byte {
	return rtReadTrace()
}

//go:nosplit
func traceAdvance(stopTrace bool) {
	rtTraceAdvance(stopTrace)
}

func traceClockNow() uint64 {
	return uint64(osNanotime())
}

//go:linkname traceClockUnitsPerSecond runtime/trace.runtime_traceClockUnitsPerSecond
func traceClockUnitsPerSecond() uint64 {
	return 1_000_000_000
}

//go:linkname traceUserTaskCreate runtime/trace.userTaskCreate
func traceUserTaskCreate(id, parentID uint64, taskType string) {
	rtTraceUserTaskCreate(id, parentID, taskType)
}

//go:linkname traceUserTaskEnd runtime/trace.userTaskEnd
func traceUserTaskEnd(id uint64) {
	rtTraceUserTaskEnd(id)
}

//go:linkname traceUserRegion runtime/trace.userRegion
func traceUserRegion(id, mode uint64, regionType string) {
	rtTraceUserRegion(id, mode, regionType)
}

//go:linkname traceUserLog runtime/trace.userLog
func traceUserLog(id uint64, category, message string) {
	rtTraceUserLog(id, category, message)
}

// --- runtime/pprof hooks ---

func pprof_goroutineProfileWithLabels(p []profilerecord.StackRecord, labels []unsafe.Pointer) (n int, ok bool) {
	return rtPprofGoroutineProfile(p, labels)
}

func rtPprofGoroutineProfile(p []profilerecord.StackRecord, labels []unsafe.Pointer) (n int, ok bool) {
	if len(p) < 1 {
		return 1, false
	}
	var pcs [32]uintptr
	cnt := Callers(2, pcs[:])
	stk := make([]uintptr, cnt)
	copy(stk, pcs[:cnt])
	p[0] = profilerecord.StackRecord{Stack: stk}
	if len(labels) > 0 {
		if gp := rtCurrentG(); gp != nil {
			labels[0] = gp.profLabels
		}
	}
	return 1, true
}

func pprof_goroutineLeakProfileWithLabels(p []profilerecord.StackRecord, labels []unsafe.Pointer) (n int, ok bool) {
	_, _ = p, labels
	return 0, true
}

func pprof_memProfileInternal(p []profilerecord.MemProfileRecord, inuseZero bool) (n int, ok bool) {
	return rtPprofMemProfileInternal(p, inuseZero)
}

func pprof_blockProfileInternal(p []profilerecord.BlockProfileRecord) (n int, ok bool) {
	_ = p
	return 0, true
}

func pprof_mutexProfileInternal(p []profilerecord.BlockProfileRecord) (n int, ok bool) {
	_ = p
	return 0, true
}

func pprof_threadCreateInternal(p []profilerecord.StackRecord) (n int, ok bool) {
	_ = p
	return 0, true
}

func pprof_fpunwindExpand(dst, src []uintptr) int {
	return copy(dst, src)
}

func pprof_makeProfStack() []uintptr {
	return make([]uintptr, 128)
}

//go:linkname pprofCyclesPerSecond runtime/pprof.runtime_cyclesPerSecond
func pprofCyclesPerSecond() int64 {
	return 1_000_000_000
}

//go:linkname pprofReadProfile runtime/pprof.readProfile
func pprofReadProfile() ([]uint64, []unsafe.Pointer, bool) {
	return rtPprofReadProfile()
}

//go:linkname pprofFrameStartLine runtime/pprof.runtime_FrameStartLine
func pprofFrameStartLine(f *Frame) int {
	if f == nil {
		return 0
	}
	return f.Line
}

//go:linkname pprofFrameSymbolName runtime/pprof.runtime_FrameSymbolName
func pprofFrameSymbolName(f *Frame) string {
	if f == nil {
		return ""
	}
	return f.Function
}

//go:linkname pprofExpandFinalInlineFrame runtime/pprof.runtime_expandFinalInlineFrame
func pprofExpandFinalInlineFrame(stk []uintptr) []uintptr {
	return stk
}

//go:linkname pprofSetProfLabel runtime/pprof.runtime_setProfLabel
func pprofSetProfLabel(labels unsafe.Pointer) {
	if gp := rtCurrentG(); gp != nil {
		gp.profLabels = labels
	}
}

//go:linkname pprofGetProfLabel runtime/pprof.runtime_getProfLabel
func pprofGetProfLabel() unsafe.Pointer {
	if gp := rtCurrentG(); gp != nil {
		return gp.profLabels
	}
	return nil
}

//go:linkname pprofGoroutineLeakCount runtime/pprof.runtime_goroutineleakcount
func pprofGoroutineLeakCount() int {
	return 0
}

//go:linkname pprofGoroutineLeakGC runtime/pprof.runtime_goroutineLeakGC
func pprofGoroutineLeakGC() {
	rtRunGC()
}

//go:linkname pprofMachVMRegion runtime/pprof.mach_vm_region
func pprofMachVMRegion(address, regionSize *uint64, info unsafe.Pointer) int32 {
	_, _, _ = address, regionSize, info
	return 1
}

//go:linkname pprofProcRegionFilename runtime/pprof.proc_regionfilename
func pprofProcRegionFilename(pid int, address uint64, buf *byte, buflen int64) int32 {
	_, _, _, _ = pid, address, buf, buflen
	return 0
}

// --- os/signal hooks ---

//go:linkname signalWaitUntilIdle os/signal.signalWaitUntilIdle
//go:nosplit
func signalWaitUntilIdle() { rtSignalWaitUntilIdle() }

//go:linkname signalEnable os/signal.signal_enable
func signalEnable(sig uint32) { rtSignalEnable(sig) }

//go:linkname signalDisable os/signal.signal_disable
func signalDisable(sig uint32) { rtSignalDisable(sig) }

//go:linkname signalIgnore os/signal.signal_ignore
func signalIgnore(sig uint32) { rtSignalIgnore(sig) }

//go:linkname signalIgnored os/signal.signal_ignored
func signalIgnored(sig uint32) bool { return rtSignalIgnored(sig) }

//go:linkname signalRecv os/signal.signal_recv
//go:nosplit
func signalRecv() uint32 { return rtSignalRecv() }

// --- runtime/debug hooks ---

func setCrashFD(fd uintptr) uintptr {
	prev := rtCrashFD
	rtCrashFD = fd
	return prev
}

//go:linkname debugReadGCStats runtime/debug.readGCStats
func debugReadGCStats(pauses *[]uint64) {
	if pauses == nil {
		return
	}
	p := *pauses
	if cap(p) < 3 {
		return
	}
	p = p[:3]
	p[0] = rtReadGCLastGC()
	p[1] = rtAtomicLoad64(&gcNumCycles)
	p[2] = 0
	*pauses = p
}

//go:linkname debugFreeOSMemory runtime/debug.freeOSMemory
func debugFreeOSMemory() {
	rtRunGC()
	if gcShouldTrimIdleSpans() {
		gcScavengeAllIdleUnlocked()
	}
}

//go:linkname debugSetMaxStack runtime/debug.setMaxStack
func debugSetMaxStack(in int) int {
	prev := rtMaxStack
	if in > 0 {
		rtMaxStack = in
	}
	return prev
}

// debugSetPanicOnFault implements runtime/debug.SetPanicOnFault per goroutine.
// gp.panicOnFault (and the early-boot fallback rtPanicOnFault) is consulted by
// the Unix SIGSEGV/SIGBUS fault-to-panic handler (fault_unix.go / fault_darwin.go /
// fault_linux.go) to convert synchronous memory faults into recoverable panics.
//
//go:linkname debugSetPanicOnFault runtime/debug.setPanicOnFault
func debugSetPanicOnFault(enabled bool) bool {
	if enabled {
		rtFaultInstall()
	}
	if gp := rtCurrentG(); gp != nil {
		prev := gp.panicOnFault
		gp.panicOnFault = enabled
		return prev
	}
	prev := rtPanicOnFault
	rtPanicOnFault = enabled
	return prev
}

//go:linkname debugSetMaxThreads runtime/debug.setMaxThreads
func debugSetMaxThreads(in int) int {
	prev := rtMaxThreads
	if in > 0 {
		rtMaxThreads = in
	}
	return prev
}

//go:linkname debugSetMemoryLimit runtime/debug.setMemoryLimit
func debugSetMemoryLimit(in int64) int64 {
	return rtSetMemoryLimit(in)
}

//go:linkname debugWriteHeapDump runtime/debug.WriteHeapDump
func debugWriteHeapDump(fd uintptr) { _ = fd }

//go:linkname debugSetTraceback runtime/debug.SetTraceback
func debugSetTraceback(level string) { _ = level }

//go:linkname debugModinfo runtime/debug.modinfo
func debugModinfo() string { return "" }
