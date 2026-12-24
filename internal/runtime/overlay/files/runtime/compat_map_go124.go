//go:build llgo && !freestanding && !go1.26

package runtime

import (
	"internal/abi"
	"internal/runtime/maps"
	"unsafe"
)

// Go 1.24-1.25 SwissMap type alias and alg/hash bridge.
type (
	abiMapType = abi.SwissMapType
	maptype    = abi.SwissMapType
)

type stringStruct struct {
	str unsafe.Pointer
	len int
}

func isDirectIface(t *_type) bool { return t.IsDirectIface() }

func initMapAlg() { alginit() }

func cloneSwissMap(t *abiMapType, m *maps.Map) *maps.Map {
	dst := makemap(t, int(m.Used()), nil)
	var it maps.Iter
	it.Init(t, m)
	for it.Next(); it.Key() != nil; it.Next() {
		p := mapassign(t, dst, it.Key())
		mapsTypedmemmove(t.Elem, p, it.Elem())
	}
	return dst
}

//go:linkname memhash runtime.memhash
func memhash(p unsafe.Pointer, h, s uintptr) uintptr {
	return memhashFallback(p, h, s)
}

//go:linkname memhash32 runtime.memhash32
func memhash32(p unsafe.Pointer, h uintptr) uintptr {
	return memhash32Fallback(p, h)
}

//go:linkname memhash64 runtime.memhash64
func memhash64(p unsafe.Pointer, h uintptr) uintptr {
	return memhash64Fallback(p, h)
}

//go:linkname strhash runtime.strhash
func strhash(a unsafe.Pointer, h uintptr) uintptr {
	x := (*stringStruct)(a)
	return memhashFallback(x.str, h, uintptr(x.len))
}
