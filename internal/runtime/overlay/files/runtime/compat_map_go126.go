//go:build llgo && !freestanding && go1.26 && !go1.27

package runtime

import (
	"internal/abi"
	"internal/runtime/maps"
	"unsafe"
)

// Go 1.26 renamed abi.SwissMapType to abi.MapType and added maps.Map.Clone.
type (
	abiMapType = abi.MapType
	maptype    = abi.MapType
)

type stringStruct struct {
	str unsafe.Pointer
	len int
}

func isDirectIface(t *_type) bool { return t.IsDirectIface() }

func initMapAlg() {}

func cloneSwissMap(t *abiMapType, m *maps.Map) *maps.Map {
	return m.Clone(t)
}

//go:linkname memhash runtime.memhash
func memhash(p unsafe.Pointer, h, s uintptr) uintptr {
	return fnv1aHash(p, s, h)
}

//go:linkname memhash32 runtime.memhash32
func memhash32(p unsafe.Pointer, h uintptr) uintptr {
	return fnv1aHash(p, 4, h)
}

//go:linkname memhash64 runtime.memhash64
func memhash64(p unsafe.Pointer, h uintptr) uintptr {
	return fnv1aHash(p, 8, h)
}

//go:linkname strhash runtime.strhash
func strhash(a unsafe.Pointer, h uintptr) uintptr {
	if a == nil {
		return fnv1aHash(nil, 0, h)
	}
	x := (*stringStruct)(a)
	if x.len <= 0 {
		return fnv1aHash(nil, 0, h)
	}
	return fnv1aHash(x.str, uintptr(x.len), h)
}
