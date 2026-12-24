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
	rt := (*llgoRType)(t)
	if rt.name != nil {
		return cstrString(rt.name)
	}
	return "<type>"
}

func (t rtype) string() string {
	if t.Type == nil {
		return "<nil>"
	}
	return rtTypeString(unsafe.Pointer(t.Type))
}

// Runtime errors pulled by math/bits and compiler arithmetic checks.
var (
	divideError   = errorString("integer divide by zero")
	overflowError = errorString("integer overflow")
)

// zeroVal is the shared zero buffer pulled by internal/runtime/maps and reflect.
var zeroVal [abi.ZeroValSize]byte

var staticuint64s [256]uint64

func init() {
	for i := range staticuint64s {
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
func (c Cleanup) Stop() { _ = c.id }

// AddCleanup attaches a cleanup function to ptr (Go 1.24+).
func AddCleanup[T, S any](ptr *T, cleanup func(S), arg S) Cleanup {
	_, _, _ = ptr, cleanup, arg
	return Cleanup{}
}

// --- Randomness backed by unmodified GOROOT internal/chacha8rand ---

var (
	randState  chacha8rand.State
	randInited bool
)

func rand() uint64 {
	if !randInited {
		var seed [32]byte
		osGetRandom(&seed[0], 32)
		randState.Init(seed)
		randInited = true
	}
	v, ok := randState.Next()
	if !ok {
		randState.Refill()
		v, _ = randState.Next()
	}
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

// reflectcall invokes fn with reflection-marshaled arguments.
func reflectcall(stackArgsType *_type, fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset, frameSize uint32, regArgs *abi.RegArgs) {
	_, _, _, _, _, _, _ = stackArgsType, fn, stackArgs, stackArgsSize, stackRetOffset, frameSize, regArgs
	gopanic(plainError("runtime.reflectcall: unimplemented in Phase 0"))
}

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

func ReadMemStats(m *MemStats) {
	if m == nil {
		return
	}
	memclrNoHeapPointers(unsafe.Pointer(m), unsafe.Sizeof(*m))
	m.EnableGC = true
}

// Frame is the information returned by Frames for each call frame.
type Frame struct {
	PC       uintptr
	Func     *Func
	Function string
	File     string
	Line     int
	Entry    uintptr
}

// Func represents a Go function in the binary.
type Func struct {
	name  string
	entry uintptr
}

func (f *Func) Name() string {
	if f == nil {
		return ""
	}
	return f.name
}

func (f *Func) Entry() uintptr {
	if f == nil {
		return 0
	}
	return f.entry
}

func (f *Func) FileLine(pc uintptr) (file string, line int) {
	_, _ = f, pc
	return "", 0
}

// Frames may be used to get function/file/line information for a slice of PCs.
type Frames struct {
	pcs []uintptr
	idx int
}

func CallersFrames(callers []uintptr) *Frames {
	return &Frames{pcs: callers}
}

func (ci *Frames) Next() (frame Frame, more bool) {
	if ci == nil || ci.idx >= len(ci.pcs) {
		return Frame{}, false
	}
	pc := ci.pcs[ci.idx]
	ci.idx++
	return Frame{PC: pc}, ci.idx < len(ci.pcs)
}

func Caller(skip int) (pc uintptr, file string, line int, ok bool) {
	_ = skip
	return 0, "", 0, false
}

func Callers(skip int, pc []uintptr) int {
	_, _ = skip, pc
	return 0
}

func FuncForPC(pc uintptr) *Func {
	_ = pc
	return nil
}

func Stack(buf []byte, all bool) int {
	_, _ = buf, all
	return 0
}
