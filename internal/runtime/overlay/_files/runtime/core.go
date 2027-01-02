//go:build llgo && !freestanding

// Package runtime implements LLGo NewGen's Go-first runtime overlay for
// native targets (Go 1.24+), reusing unmodified self-contained pure-Go GOROOT
// files (complex.go, float.go, utf8.go) and unmodified GOROOT
// internal/runtime/maps and internal/chacha8rand.
package runtime

import (
	"internal/abi"
	"internal/chacha8rand"
	"internal/runtime/sys"
	"unsafe"
)

// rtNotInHeap aliases internal/runtime/sys.NotInHeap on full GOROOT builds.
type rtNotInHeap = sys.NotInHeap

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

func rtRuntimeErrorPanic(msg string) {
	var e any = errorString(msg)
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&e)))
}

func rtRangeFuncPanic(code int) {
	switch code {
	case 1:
		gopanic(errorString("range function continued iteration after function for loop body returned false"))
	case 2:
		gopanic(errorString("range function continued iteration after loop body panic"))
	case 4:
		gopanic(errorString("range function recovered a loop body panic and did not resume panicking"))
	default:
		gopanic(errorString("range function continued iteration after whole loop exit"))
	}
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

//go:nosplit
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
// Using gcZeroSentinel elements preserves abi.ZeroValSize bytes while guaranteeing
// 64-byte static alignment so missing-key map lookups can load 16B/32B/64B SIMD
// values safely via aligned instructions.
var zeroVal [abi.ZeroValSize / 64]gcZeroSentinel

const (
	_ uint = uint(int64(unsafe.Sizeof(zeroVal)) - abi.ZeroValSize)
	_ uint = uint(abi.ZeroValSize - int64(unsafe.Sizeof(zeroVal)))
	_ uint = uint(int64(unsafe.Alignof(zeroVal)) - 64)
	_ uint = uint(64 - int64(unsafe.Alignof(zeroVal)))
)

var staticuint64s = [256]uint64{
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f,
	0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f,
	0x40, 0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
	0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x5b, 0x5c, 0x5d, 0x5e, 0x5f,
	0x60, 0x61, 0x62, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f,
	0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78, 0x79, 0x7a, 0x7b, 0x7c, 0x7d, 0x7e, 0x7f,
	0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a, 0x8b, 0x8c, 0x8d, 0x8e, 0x8f,
	0x90, 0x91, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98, 0x99, 0x9a, 0x9b, 0x9c, 0x9d, 0x9e, 0x9f,
	0xa0, 0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7, 0xa8, 0xa9, 0xaa, 0xab, 0xac, 0xad, 0xae, 0xaf,
	0xb0, 0xb1, 0xb2, 0xb3, 0xb4, 0xb5, 0xb6, 0xb7, 0xb8, 0xb9, 0xba, 0xbb, 0xbc, 0xbd, 0xbe, 0xbf,
	0xc0, 0xc1, 0xc2, 0xc3, 0xc4, 0xc5, 0xc6, 0xc7, 0xc8, 0xc9, 0xca, 0xcb, 0xcc, 0xcd, 0xce, 0xcf,
	0xd0, 0xd1, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7, 0xd8, 0xd9, 0xda, 0xdb, 0xdc, 0xdd, 0xde, 0xdf,
	0xe0, 0xe1, 0xe2, 0xe3, 0xe4, 0xe5, 0xe6, 0xe7, 0xe8, 0xe9, 0xea, 0xeb, 0xec, 0xed, 0xee, 0xef,
	0xf0, 0xf1, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8, 0xf9, 0xfa, 0xfb, 0xfc, 0xfd, 0xfe, 0xff,
}

func getStaticuint64s() *[256]uint64 { return &staticuint64s }

func convT(rtti, src unsafe.Pointer) unsafe.Pointer {
	var sz uintptr
	noscan := false
	if rtti != nil {
		t := (*rtABIType)(rtti)
		sz = t.size
		noscan = t.ptrBytes == 0
	}
	if src != nil {
		if noscan && sz <= 8 {
			switch sz {
			case 1:
				return unsafe.Add(unsafe.Pointer(&staticuint64s[0]), uintptr(*(*uint8)(src))*8)
			case 2:
				if uintptr(src)&1 == 0 {
					if v := *(*uint16)(src); v < 256 {
						return unsafe.Add(unsafe.Pointer(&staticuint64s[0]), uintptr(v)*8)
					}
				}
			case 4:
				if uintptr(src)&3 == 0 {
					if v := *(*uint32)(src); v < 256 {
						return unsafe.Add(unsafe.Pointer(&staticuint64s[0]), uintptr(v)*8)
					}
				}
			case 8:
				if uintptr(src)&7 == 0 {
					if v := *(*uint64)(src); v < 256 {
						return unsafe.Add(unsafe.Pointer(&staticuint64s[0]), uintptr(v)*8)
					}
				}
			}
		} else {
			ws := unsafe.Sizeof(uintptr(0))
			if uintptr(src)&(ws-1) == 0 {
				if sz == 2*ws && *(*uintptr)(src) == 0 && *(*uintptr)(unsafe.Add(src, ws)) == 0 {
					return unsafe.Pointer(&zeroVal[0])
				}
				if sz == 3*ws && *(*uintptr)(src) == 0 && *(*uintptr)(unsafe.Add(src, ws)) == 0 && *(*uintptr)(unsafe.Add(src, 2*ws)) == 0 {
					return unsafe.Pointer(&zeroVal[0])
				}
			}
		}
	}
	if noscan && sz > 0 && src != nil {
		p := gcAllocNoScanUninit(sz)
		convTCopy(p, src, sz)
		return p
	}
	var p unsafe.Pointer
	if !noscan && rtti != nil {
		p = gcAlloc(sz, rtti)
	} else {
		p = gcAllocObject(sz, noscan)
	}
	if sz > 0 && src != nil {
		convTCopy(p, src, sz)
	}
	return p
}

// convTCopy copies sz bytes from src into freshly allocated interface payload p,
// inlining common 8/16/24/32-byte word-aligned copies without a C memmove call.
//
//go:nosplit
func convTCopy(p, src unsafe.Pointer, sz uintptr) {
	if (uintptr(src)|uintptr(p))&7 == 0 {
		switch sz {
		case 8:
			*(*uint64)(p) = *(*uint64)(src)
			return
		case 16:
			*(*[2]uint64)(p) = *(*[2]uint64)(src)
			return
		case 24:
			*(*[3]uint64)(p) = *(*[3]uint64)(src)
			return
		case 32:
			*(*[4]uint64)(p) = *(*[4]uint64)(src)
			return
		}
	}
	memmove(p, src, sz)
}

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

//go:noinline
func randSlow() uint64 {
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
	if mp := gTLS.m; mp != nil {
		if v == 0 || v == 0x9e3779b97f4a7c15 {
			mp.randState = 1
		} else {
			mp.randState = v
		}
	}
	return v
}

func rand() uint64 {
	if mp := gTLS.m; mp != nil {
		x := mp.randState
		if x != 0 && x != 0x9e3779b97f4a7c15 {
			x += 0x9e3779b97f4a7c15
			mp.randState = x
			z := (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
			z = (z ^ (z >> 27)) * 0x94d049bb133111eb
			return z ^ (z >> 31)
		}
	}
	return randSlow()
}

func randn(n uint32) uint32 {
	if n == 0 {
		return 0
	}
	return uint32((uint64(uint32(rand())) * uint64(n)) >> 32)
}

func bootstrapRand() uint64 { return randSlow() }
func fastrand64() uint64    { return rand() }

func nanotime() int64 { return osNanotime() }

func write(fd uintptr, p unsafe.Pointer, n int32) int32 {
	return osWriteFD(fd, p, n)
}

func fcntl(fd, cmd, arg int32) (int32, int32) {
	return osFcntl(fd, cmd, arg)
}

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
	lastGC       uint64
	numGC        uint32
	numForcedGC  uint32
}

func rtCollectMemSnapshot() rtMemSnapshot {
	gcSweepAllRemaining()
	var live, totalAlloc, totalAllocs, cycles, forced, freed, osHeap, nextT, cframeOS uint64
	rtReadGCAllStats(&live, &totalAlloc, &totalAllocs, &cycles, &forced, &freed)
	lastGC := rtReadGCLastGC()
	rtReadGCExtraStats(&osHeap, nil, nil, &nextT)
	rtReadCFrameStats(nil, nil, nil, &cframeOS)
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
		lastGC:      lastGC,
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
	m.LastGC = snap.lastGC
	m.EnableGC = true
}

//go:linkname reflectliteResolveNameOff internal/reflectlite.resolveNameOff
func reflectliteResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(ptrInModule, off)
}

//go:linkname reflectliteResolveTypeOff internal/reflectlite.resolveTypeOff
func reflectliteResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}
