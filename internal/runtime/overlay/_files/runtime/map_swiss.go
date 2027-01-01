//go:build llgo && !freestanding

package runtime

import (
	"internal/abi"
	"internal/runtime/maps"
	"unsafe"
)

// Go 1.24+ SwissMap bridge delegating 100% of SwissTable storage, probing,
// growth, fast32/fast64/faststr paths, iteration, and cloning directly to
// unmodified GOROOT internal/runtime/maps.

//go:linkname mapsErrNilAssign internal/runtime/maps.errNilAssign
var mapsErrNilAssign error

var (
	rtMapsInitLock rtMutex
	mapsAlgDone    uint32
)

func init() {
	mapsErrNilAssign = plainError("assignment to entry in nil map")
	ensureMapsAlgInit()
}

//go:noinline
func ensureMapsAlgInitSlow() {
	rtMapsInitLock.lock()
	if rtAtomicLoad32(&mapsAlgDone) == 0 {
		initMapAlg()
		rtAtomicStore32(&mapsAlgDone, 1)
	}
	rtMapsInitLock.unlock()
}

func ensureMapsAlgInit() {
	if rtAtomicLoadRelaxed32(&mapsAlgDone) != 0 {
		return
	}
	ensureMapsAlgInitSlow()
}

// --- Runtime hooks pushed into unmodified GOROOT internal/runtime/maps ---

//go:linkname mapsFatal internal/runtime/maps.fatal
func mapsFatal(s string) {
	rtFatalWrite("fatal error: ")
	rtFatalWrite(s)
	rtFatalWrite("\n")
	osExit(2)
}

//go:noinline
//go:nosplit
func rtMapsRandSeedSlow() uint64 {
	mp := rtCurrentM()
	if mp == nil {
		return 0x9e3779b97f4a7c15
	}
	x := mp.randState
	if x == 0 {
		x = uint64(osNanotime()) ^ (uint64(mp.id+1) * 0x9e3779b97f4a7c15) ^ 0x2545f4914f6cdd1d
	}
	x += 0x9e3779b97f4a7c15
	mp.randState = x
	z := x
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// rtMapsFastRand returns a fast lock-free per-M SplitMix64 random value for
// per-map hash seeds and iteration randomization (seeded lazily per M from
// nanotime and M ID, avoiding rtRandLock + chacha8rand on every make(map)).
//
//go:nosplit
func rtMapsFastRand() uint64 {
	mp := gTLS.m
	if mp == nil {
		return rtMapsRandSeedSlow()
	}
	x := mp.randState
	if x == 0 {
		return rtMapsRandSeedSlow()
	}
	x += 0x9e3779b97f4a7c15
	mp.randState = x
	z := x
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

//go:linkname mapsRand internal/runtime/maps.rand
//go:nosplit
func mapsRand() uint64 { return uint64(trimHash(uintptr(rtMapsFastRand()))) }

//go:linkname mapsBootstrapRand internal/runtime/maps.bootstrapRand
func mapsBootstrapRand() uint64 { return rand() }

//go:linkname mapsNewobject internal/runtime/maps.newobject
func mapsNewobject(t *abi.Type) unsafe.Pointer {
	if t == nil || t.Size_ == 0 {
		return unsafe.Pointer(&zeroVal[0])
	}
	if t.PtrBytes == 0 {
		return gcAllocNoScan(t.Size_)
	}
	return gcAlloc(t.Size_, unsafe.Pointer(t))
}

//go:linkname mapsNewarray internal/runtime/maps.newarray
func mapsNewarray(t *abi.Type, n int) unsafe.Pointer {
	if t == nil || t.Size_ == 0 || n <= 0 {
		return unsafe.Pointer(&zeroVal[0])
	}
	total := t.Size_ * uintptr(n)
	if t.PtrBytes == 0 {
		return gcAllocNoScan(total)
	}
	return gcAlloc(total, unsafe.Pointer(t))
}

//go:linkname mapsTypedmemmove internal/runtime/maps.typedmemmove
func mapsTypedmemmove(t *abi.Type, dst, src unsafe.Pointer) {
	if t == nil || t.Size_ == 0 {
		return
	}
	if t.PtrBytes > 0 {
		gcWriteBarrierRange(dst, t.PtrBytes)
	}
	memmove(dst, src, t.Size_)
	if t.PtrBytes > 0 {
		gcWriteBarrierRange(dst, t.PtrBytes)
	}
}

//go:linkname mapsTypedmemclr internal/runtime/maps.typedmemclr
func mapsTypedmemclr(t *abi.Type, ptr unsafe.Pointer) {
	if t == nil || t.Size_ == 0 {
		return
	}
	if t.PtrBytes > 0 {
		gcWriteBarrierRange(ptr, t.PtrBytes)
	}
	memclrNoHeapPointers(ptr, t.Size_)
}

//go:linkname mapsTypeString internal/runtime/maps.typeString
func mapsTypeString(t *abi.Type) string {
	return rtTypeString(unsafe.Pointer(t))
}

// --- Core map entrypoints called by Stage 6 lowering ---

// Compile-time layout assertion matching Stage 6 stackMapHdrSize and
// internStackMapHdrRTTI (48B on 64-bit, 32B on 32-bit).
const (
	_ uint = uint(int64(unsafe.Sizeof(maps.Map{})) - int64(16+4*unsafe.Sizeof(uintptr(0))))
	_ uint = uint(int64(16+4*unsafe.Sizeof(uintptr(0))) - int64(unsafe.Sizeof(maps.Map{})))
)

// rtMapHdr mirrors the fixed leading fields of Go 1.24+ internal/runtime/maps.Map
// (used @0, seed @8, dirPtr @8+wordSize).
type rtMapHdr struct {
	used uint64
	seed uintptr
}

const (
	_ uint = uint(int64(unsafe.Offsetof(rtMapHdr{}.seed)) - 8)
	_ uint = uint(8 - int64(unsafe.Offsetof(rtMapHdr{}.seed)))

	mapGroupSlots = 8
	maxMapAlloc   = uintptr(1) << (unsafe.Sizeof(uintptr(0))*6 - 2)
)

func makemap_small() *maps.Map {
	ensureMapsAlgInit()
	return maps.NewEmptyMap()
}

//go:noinline
func makemapSlow(t *abiMapType, hint int, m *maps.Map) *maps.Map {
	ensureMapsAlgInit()
	if hint < 0 {
		hint = 0
	}
	return maps.NewMap(t, uintptr(hint), m, maxMapAlloc)
}

func makemap(t *abiMapType, hint int, m *maps.Map) *maps.Map {
	if m != nil && hint >= 0 && hint <= mapGroupSlots && rtAtomicLoadRelaxed32(&mapsAlgDone) != 0 {
		if mp := gTLS.m; mp != nil && mp.randState != 0 {
			x := mp.randState + 0x9e3779b97f4a7c15
			mp.randState = x
			z := (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
			z = (z ^ (z >> 27)) * 0x94d049bb133111eb
			(*rtMapHdr)(unsafe.Pointer(m)).seed = trimHash(uintptr(z ^ (z >> 31)))
			return m
		}
		(*rtMapHdr)(unsafe.Pointer(m)).seed = trimHash(uintptr(rtMapsRandSeedSlow()))
		return m
	}
	return makemapSlow(t, hint, m)
}

func makemap64(t *abiMapType, hint int64, m *maps.Map) *maps.Map {
	if int64(int(hint)) != hint {
		hint = 0
	}
	return makemap(t, int(hint), m)
}

// Pushed from unmodified GOROOT internal/runtime/maps via //go:linkname.
//
//go:linkname mapaccess1
func mapaccess1(t *abiMapType, m *maps.Map, key unsafe.Pointer) unsafe.Pointer

//go:linkname mapaccess2
func mapaccess2(t *abiMapType, m *maps.Map, key unsafe.Pointer) (unsafe.Pointer, bool)

//go:linkname mapassign
func mapassign(t *abiMapType, m *maps.Map, key unsafe.Pointer) unsafe.Pointer

//go:linkname mapaccess1_faststr
func mapaccess1_faststr(t *abiMapType, m *maps.Map, ky string) unsafe.Pointer

//go:linkname mapaccess2_faststr
func mapaccess2_faststr(t *abiMapType, m *maps.Map, ky string) (unsafe.Pointer, bool)

//go:linkname mapassign_faststr
func mapassign_faststr(t *abiMapType, m *maps.Map, s string) unsafe.Pointer

//go:linkname mapdelete_faststr
func mapdelete_faststr(t *abiMapType, m *maps.Map, ky string)

//go:linkname mapaccess1_fast64
func mapaccess1_fast64(t *abiMapType, m *maps.Map, key uint64) unsafe.Pointer

//go:linkname mapaccess2_fast64
func mapaccess2_fast64(t *abiMapType, m *maps.Map, key uint64) (unsafe.Pointer, bool)

//go:linkname mapassign_fast64
func mapassign_fast64(t *abiMapType, m *maps.Map, key uint64) unsafe.Pointer

//go:linkname mapdelete_fast64
func mapdelete_fast64(t *abiMapType, m *maps.Map, key uint64)

//go:linkname mapaccess1_fast32
func mapaccess1_fast32(t *abiMapType, m *maps.Map, key uint32) unsafe.Pointer

//go:linkname mapaccess2_fast32
func mapaccess2_fast32(t *abiMapType, m *maps.Map, key uint32) (unsafe.Pointer, bool)

//go:linkname mapassign_fast32
func mapassign_fast32(t *abiMapType, m *maps.Map, key uint32) unsafe.Pointer

//go:linkname mapdelete_fast32
func mapdelete_fast32(t *abiMapType, m *maps.Map, key uint32)

func mapaccess(t *abiMapType, m *maps.Map, key unsafe.Pointer) (unsafe.Pointer, bool) {
	return mapaccess2(t, m, key)
}

func mapdelete(t *abiMapType, m *maps.Map, key unsafe.Pointer) {
	m.Delete(t, key)
}

func mapclear(t *abiMapType, m *maps.Map) {
	m.Clear(t)
}

func maplen(m *maps.Map) int {
	if m == nil {
		return 0
	}
	return int(m.Used())
}

func mapiterinit(t *abiMapType, m *maps.Map, it *maps.Iter) {
	it.Init(t, m)
	it.Next()
}

func mapiternext(it *maps.Iter) {
	it.Next()
}

// --- Reflect, internal/reflectlite, and maps.Clone runtime bridges ---

//go:linkname reflectliteMaplen internal/reflectlite.maplen
func reflectliteMaplen(m *maps.Map) int { return maplen(m) }

//go:linkname reflectMaplen reflect.maplen
func reflectMaplen(m *maps.Map) int { return maplen(m) }

//go:linkname reflectMakemap reflect.makemap
func reflectMakemap(t *abiMapType, cap int) *maps.Map {
	if t != nil {
		rtCheckReflectNotInHeap((*rtABIType)(unsafe.Pointer(t.Key)), "MakeMap")
		rtCheckReflectNotInHeap((*rtABIType)(unsafe.Pointer(t.Elem)), "MakeMap")
	}
	if t.Key.Equal == nil {
		gopanic(plainError("runtime.reflect_makemap: unsupported map key type"))
	}
	return makemap(t, cap, nil)
}

//go:linkname reflectMapaccess reflect.mapaccess
func reflectMapaccess(t *abiMapType, m *maps.Map, key unsafe.Pointer) unsafe.Pointer {
	elem, ok := mapaccess2(t, m, key)
	if !ok {
		return nil
	}
	return elem
}

//go:linkname reflectMapaccessFaststr reflect.mapaccess_faststr
func reflectMapaccessFaststr(t *abiMapType, m *maps.Map, key string) unsafe.Pointer {
	elem, ok := mapaccess2_faststr(t, m, key)
	if !ok {
		return nil
	}
	return elem
}

//go:linkname reflectMapassign0 reflect.mapassign0
func reflectMapassign0(t *abiMapType, m *maps.Map, key, elem unsafe.Pointer) {
	p := mapassign(t, m, key)
	mapsTypedmemmove(t.Elem, p, elem)
}

//go:linkname reflectMapassignFaststr0 reflect.mapassign_faststr0
func reflectMapassignFaststr0(t *abiMapType, m *maps.Map, key string, elem unsafe.Pointer) {
	p := mapassign_faststr(t, m, key)
	mapsTypedmemmove(t.Elem, p, elem)
}

//go:linkname reflectMapdelete reflect.mapdelete
func reflectMapdelete(t *abiMapType, m *maps.Map, key unsafe.Pointer) { mapdelete(t, m, key) }

//go:linkname reflectMapdeleteFaststr reflect.mapdelete_faststr
func reflectMapdeleteFaststr(t *abiMapType, m *maps.Map, key string) { mapdelete_faststr(t, m, key) }

//go:linkname reflectMapclear reflect.mapclear
func reflectMapclear(t *abiMapType, m *maps.Map) { mapclear(t, m) }

//go:linkname reflectMapiterinit reflect.mapiterinit
func reflectMapiterinit(t *abiMapType, m *maps.Map, it *maps.Iter) { mapiterinit(t, m, it) }

//go:linkname reflectMapiternext reflect.mapiternext
func reflectMapiternext(it *maps.Iter) { mapiternext(it) }

//go:linkname reflectMapiterkey reflect.mapiterkey
func reflectMapiterkey(it *maps.Iter) unsafe.Pointer {
	if it == nil {
		return nil
	}
	return it.Key()
}

//go:linkname reflectMapiterelem reflect.mapiterelem
func reflectMapiterelem(it *maps.Iter) unsafe.Pointer {
	if it == nil {
		return nil
	}
	return it.Elem()
}

//go:linkname mapsClone maps.clone
func mapsClone(m any) any {
	ef := *(*efaceWord)(unsafe.Pointer(&m))
	if ef.data == nil {
		return m
	}
	ensureMapsAlgInit()
	typ := (*abiMapType)(ef.typ)
	cloned := cloneSwissMap(typ, (*maps.Map)(ef.data))
	out := efaceWord{typ: ef.typ, data: unsafe.Pointer(cloned)}
	return *(*any)(unsafe.Pointer(&out))
}
