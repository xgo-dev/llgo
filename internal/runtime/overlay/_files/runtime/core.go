//go:build llgo && !freestanding

// Package runtime implements LLGo NewGen's Go-first runtime overlay for
// native targets (Go 1.24+), reusing unmodified self-contained pure-Go GOROOT
// files (complex.go, float.go, utf8.go) and unmodified GOROOT
// internal/runtime/maps and internal/chacha8rand.
package runtime

import (
	"internal/abi"
	"internal/chacha8rand"
	"unsafe"
)

// Compiler is the name of the compiler toolchain that built the running binary.
const Compiler = "gc"

// Error identifies a run time error.
type Error interface {
	error
	RuntimeError()
}

type plainError string

func (e plainError) RuntimeError() {}
func (e plainError) Error() string { return string(e) }

type errorString string

func (e errorString) RuntimeError() {}
func (e errorString) Error() string { return "runtime error: " + string(e) }

func rtRuntimeErrorPanic(msg string) { gopanic(errorString(msg)) }

func rtPanicTypeAssertion(interRaw, actualRaw, assertedRaw unsafe.Pointer) {
	gopanic(&TypeAssertionError{
		_interface: (*_type)(interRaw),
		concrete:   (*_type)(actualRaw),
		asserted:   (*_type)(assertedRaw),
	})
}

// TypeAssertionError explains a failed type assertion.
type TypeAssertionError struct {
	_interface    *_type
	concrete      *_type
	asserted      *_type
	missingMethod string
}

func (*TypeAssertionError) RuntimeError() {}

func (e *TypeAssertionError) Error() string {
	inter := "interface"
	if e._interface != nil {
		inter = toRType(e._interface).string()
	}
	as := toRType(e.asserted).string()
	if e.concrete == nil {
		return "interface conversion: " + inter + " is nil, not " + as
	}
	cs := toRType(e.concrete).string()
	if e.missingMethod == "" {
		return "interface conversion: " + inter + " is " + cs + ", not " + as
	}
	return "interface conversion: " + cs + " is not " + as + ": missing method " + e.missingMethod
}

type _type = abi.Type

type rtype struct {
	*abi.Type
}

func toRType(t *abi.Type) rtype { return rtype{t} }

func rtTypeString(t unsafe.Pointer) string {
	if t == nil {
		return "<nil>"
	}
	if s := rtTypeName((*rtABIType)(t)); s != "" {
		return s
	}
	return "<type>"
}

func rtABIMapTypeSize() uintptr {
	return unsafe.Sizeof(abiMapType{})
}

// Compile-time layout assertions enforcing 100% byte-for-byte parity between
// iface.go's zero-dependency rtABI* mirrors and GOROOT internal/abi.*.
const (
	_ uint = uint(int64(unsafe.Sizeof(rtABIType{})) - int64(unsafe.Sizeof(abi.Type{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.Type{})) - int64(unsafe.Sizeof(rtABIType{})))
	_ uint = uint(int64(unsafe.Offsetof(rtABIType{}.equal)) - int64(unsafe.Offsetof(abi.Type{}.Equal)))
	_ uint = uint(int64(unsafe.Offsetof(abi.Type{}.Equal)) - int64(unsafe.Offsetof(rtABIType{}.equal)))
	_ uint = uint(int64(unsafe.Offsetof(rtABIType{}.gcData)) - int64(unsafe.Offsetof(abi.Type{}.GCData)))
	_ uint = uint(int64(unsafe.Offsetof(abi.Type{}.GCData)) - int64(unsafe.Offsetof(rtABIType{}.gcData)))
	_ uint = uint(int64(unsafe.Offsetof(rtABIType{}.str)) - int64(unsafe.Offsetof(abi.Type{}.Str)))
	_ uint = uint(int64(unsafe.Offsetof(abi.Type{}.Str)) - int64(unsafe.Offsetof(rtABIType{}.str)))
	_ uint = uint(int64(unsafe.Offsetof(rtABIType{}.ptrToThis)) - int64(unsafe.Offsetof(abi.Type{}.PtrToThis)))
	_ uint = uint(int64(unsafe.Offsetof(abi.Type{}.PtrToThis)) - int64(unsafe.Offsetof(rtABIType{}.ptrToThis)))
	_ uint = uint(int64(unsafe.Sizeof(rtABIUncommonType{})) - int64(unsafe.Sizeof(abi.UncommonType{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.UncommonType{})) - int64(unsafe.Sizeof(rtABIUncommonType{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIMethod{})) - int64(unsafe.Sizeof(abi.Method{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.Method{})) - int64(unsafe.Sizeof(rtABIMethod{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIImethod{})) - int64(unsafe.Sizeof(abi.Imethod{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.Imethod{})) - int64(unsafe.Sizeof(rtABIImethod{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIStructType{})) - int64(unsafe.Sizeof(abi.StructType{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.StructType{})) - int64(unsafe.Sizeof(rtABIStructType{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIInterfaceType{})) - int64(unsafe.Sizeof(abi.InterfaceType{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.InterfaceType{})) - int64(unsafe.Sizeof(rtABIInterfaceType{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIArrayType{})) - int64(unsafe.Sizeof(abi.ArrayType{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.ArrayType{})) - int64(unsafe.Sizeof(rtABIArrayType{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIPtrType{})) - int64(unsafe.Sizeof(abi.PtrType{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.PtrType{})) - int64(unsafe.Sizeof(rtABIPtrType{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABISliceType{})) - int64(unsafe.Sizeof(abi.SliceType{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.SliceType{})) - int64(unsafe.Sizeof(rtABISliceType{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIChanType{})) - int64(unsafe.Sizeof(abi.ChanType{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.ChanType{})) - int64(unsafe.Sizeof(rtABIChanType{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIFuncType{})) - int64(unsafe.Sizeof(abi.FuncType{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.FuncType{})) - int64(unsafe.Sizeof(rtABIFuncType{})))
	_ uint = uint(int64(unsafe.Sizeof(rtABIITab{})) - int64(unsafe.Sizeof(abi.ITab{})))
	_ uint = uint(int64(unsafe.Sizeof(abi.ITab{})) - int64(unsafe.Sizeof(rtABIITab{})))
	_ uint = uint(int64(unsafe.Offsetof(rtABIMapTypeHead{}.key)) - int64(unsafe.Offsetof(abiMapType{}.Key)))
	_ uint = uint(int64(unsafe.Offsetof(abiMapType{}.Key)) - int64(unsafe.Offsetof(rtABIMapTypeHead{}.key)))
	_ uint = uint(int64(unsafe.Offsetof(rtABIMapTypeHead{}.elem)) - int64(unsafe.Offsetof(abiMapType{}.Elem)))
	_ uint = uint(int64(unsafe.Offsetof(abiMapType{}.Elem)) - int64(unsafe.Offsetof(rtABIMapTypeHead{}.elem)))
	_ uint = uint(int64(unsafe.Offsetof(rtABIMapTypeHead{}.group)) - int64(unsafe.Offsetof(abiMapType{}.Group)))
	_ uint = uint(int64(unsafe.Offsetof(abiMapType{}.Group)) - int64(unsafe.Offsetof(rtABIMapTypeHead{}.group)))
	_ uint = uint(int64(unsafe.Offsetof(rtABIMapTypeHead{}.hasher)) - int64(unsafe.Offsetof(abiMapType{}.Hasher)))
	_ uint = uint(int64(unsafe.Offsetof(abiMapType{}.Hasher)) - int64(unsafe.Offsetof(rtABIMapTypeHead{}.hasher)))
)

func (t rtype) string() string {
	if t.Type == nil {
		return "<nil>"
	}
	return rtTypeString(unsafe.Pointer(t.Type))
}

// Runtime errors pulled by math/bits and compiler arithmetic checks.
var (
	divideError   error = errorString("integer divide by zero")
	overflowError error = errorString("integer overflow")
)

// zeroVal is the shared zero buffer pulled by internal/runtime/maps and reflect.
var zeroVal [abi.ZeroValSize]byte

var staticuint64s [256]uint64

func init() {
	for i := 0; i < len(staticuint64s); i++ {
		staticuint64s[i] = uint64(i)
	}
}

func getStaticuint64s() *[256]uint64 { return &staticuint64s }

func Version() string { return defaultGoVersion }
func GOROOT() string  { return defaultGOROOT }

// Cleanup is a handle to a registered cleanup function (Go 1.24+).
type Cleanup struct {
	id uint64
}

// Stop cancels a registered cleanup.
func (c Cleanup) Stop() { gcStopCleanup(c.id) }

func makeCleanupClosure[S any](cleanup func(S), arg S) func() {
	return func() {
		cleanup(arg)
	}
}

// AddCleanup attaches a cleanup function to ptr (Go 1.24+).
func AddCleanup[T, S any](ptr *T, cleanup func(S), arg S) Cleanup {
	if ptr == nil {
		gopanic(plainError("runtime.AddCleanup: ptr is nil"))
	}
	var argAny any = arg
	argEF := *(*efaceWord)(unsafe.Pointer(&argAny))
	if argEF.typ != nil {
		kind := (*rtABIType)(argEF.typ).kind & abiKindMask
		if (kind == abiKindPointer || kind == abiKindUnsafePtr) && argEF.data == unsafe.Pointer(ptr) {
			gopanic(plainError("runtime.AddCleanup: ptr is equal to arg, cleanup will never run"))
		}
	}
	if cleanup == nil {
		return Cleanup{}
	}
	cb := makeCleanupClosure(cleanup, arg)
	return Cleanup{id: gcAddCleanup(unsafe.Pointer(ptr), cb)}
}

// --- Randomness backed by unmodified GOROOT internal/chacha8rand ---

var (
	rtRandLock rtMutex
	randState  chacha8rand.State
	randSeed   [32]byte
	randInited bool
)

func rand() uint64 {
	rtRandLock.lock()
	if !randInited {
		osGetRandom(&randSeed[0], 32)
		randState.Init(randSeed)
		randInited = true
	}
	v, ok := randState.Next()
	if !ok {
		randState.Refill()
		v, _ = randState.Next()
	}
	rtRandLock.unlock()
	return v
}

func randn(n uint32) uint32 {
	if n == 0 {
		return 0
	}
	return uint32((uint64(uint32(rand())) * uint64(n)) >> 32)
}

func bootstrapRand() uint64 { return rand() }
func fastrand64() uint64    { return rand() }

func nanotime() int64 { return osNanotime() }

func write(fd uintptr, p unsafe.Pointer, n int32) int32 {
	return osWriteFD(fd, p, n)
}

func fcntl(fd, cmd, arg int32) (int32, int32) {
	return osFcntl(fd, cmd, arg)
}

func vgetrandom(p []byte, flags uint32) (ret int, supported bool) {
	_, _ = p, flags
	return 0, false
}

func getAuxv() []uintptr { return nil }

func throw(s string) { gopanic(plainError(s)) }
func fatal(s string) { gopanic(plainError(s)) }

// --- Memory statistics & stack introspection ---

// MemStats records statistics about the memory allocator.
type MemStats struct {
	Alloc         uint64
	TotalAlloc    uint64
	Sys           uint64
	Lookups       uint64
	Mallocs       uint64
	Frees         uint64
	HeapAlloc     uint64
	HeapSys       uint64
	HeapIdle      uint64
	HeapInuse     uint64
	HeapReleased  uint64
	HeapObjects   uint64
	StackInuse    uint64
	StackSys      uint64
	MSpanInuse    uint64
	MSpanSys      uint64
	MCacheInuse   uint64
	MCacheSys     uint64
	BuckHashSys   uint64
	GCSys         uint64
	OtherSys      uint64
	NextGC        uint64
	LastGC        uint64
	PauseTotalNs  uint64
	PauseNs       [256]uint64
	PauseEnd      [256]uint64
	NumGC         uint32
	NumForcedGC   uint32
	GCCPUFraction float64
	EnableGC      bool
	DebugGC       bool
	BySize        [61]struct {
		Size    uint32
		Mallocs uint64
		Frees   uint64
	}
}

type rtMemSnapshot struct {
	live         uint64
	totalAlloc   uint64
	mallocs      uint64
	frees        uint64
	heapObjects  uint64
	heapSys      uint64
	heapIdle     uint64
	heapReleased uint64
	sys          uint64
	nextGC       uint64
	numGC        uint32
	numForcedGC  uint32
}

func rtCollectMemSnapshot() rtMemSnapshot {
	var live, totalAlloc, cycles, freed, osHeap, nextT, cframeOS uint64
	rtReadGCStats(&live, &totalAlloc, &cycles, &freed)
	rtReadGCExtraStats(&osHeap, nil, nil, &nextT)
	rtReadCFrameStats(nil, nil, nil, &cframeOS)
	var totalAllocs, unusedObjs, forced uint64
	gcHeapLock.lock()
	totalAllocs = rtAtomicLoad64(&gcTotalAllocs)
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		totalAllocs += mp.localAllocs
		_, uo := gcEstimateUnusedTLAB(mp)
		unusedObjs += uo
	}
	cycles = gcNumCycles
	forced = rtAtomicLoad64(&gcNumForcedCycles)
	gcHeapLock.unlock()
	if totalAllocs >= unusedObjs {
		totalAllocs -= unusedObjs
	} else {
		totalAllocs = 0
	}
	if forced > cycles {
		forced = cycles
	}
	var heapObjs, heapIdle uint64
	if totalAllocs >= freed {
		heapObjs = totalAllocs - freed
	}
	if osHeap >= live {
		heapIdle = osHeap - live
	}
	return rtMemSnapshot{
		live:        live,
		totalAlloc:  totalAlloc,
		mallocs:     totalAllocs,
		frees:       freed,
		heapObjects: heapObjs,
		heapSys:     osHeap,
		heapIdle:    heapIdle,
		sys:         osHeap + cframeOS,
		nextGC:      nextT,
		numGC:       uint32(cycles),
		numForcedGC: uint32(forced),
	}
}

func ReadMemStats(m *MemStats) {
	if m == nil {
		return
	}
	memclrNoHeapPointers(unsafe.Pointer(m), unsafe.Sizeof(*m))
	snap := rtCollectMemSnapshot()
	m.Alloc = snap.live
	m.TotalAlloc = snap.totalAlloc
	m.HeapAlloc = snap.live
	m.Mallocs = snap.mallocs
	m.Frees = snap.frees
	m.HeapObjects = snap.heapObjects
	m.NumGC = snap.numGC
	m.NumForcedGC = snap.numForcedGC
	m.HeapSys = snap.heapSys
	m.HeapInuse = snap.live
	m.HeapIdle = snap.heapIdle
	m.HeapReleased = snap.heapReleased
	m.Sys = snap.sys
	m.NextGC = snap.nextGC
	m.EnableGC = true
}
