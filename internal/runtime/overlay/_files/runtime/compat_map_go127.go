//go:build llgo && !freestanding && go1.27

package runtime

import (
	"internal/abi"
	"internal/runtime/maps"
	"unsafe"
)

// Go 1.27+ moved hash algorithm initialization into internal/runtime/maps.AlgInit.
type abiMapType = abi.MapType

func initMapAlg() { maps.AlgInit() }

func cloneSwissMap(t *abiMapType, m *maps.Map) *maps.Map {
	return m.Clone(t)
}

// memhash, memhash32, memhash64, and strhash delegate to internal/runtime/maps
// hashing for hash/maphash and synthesized RTTI hash helpers.
//
//go:linkname memhash runtime.memhash
func memhash(p unsafe.Pointer, h, s uintptr) uintptr {
	return maps.MemHash(p, h, s)
}

//go:linkname memhash32 runtime.memhash32
func memhash32(p unsafe.Pointer, h uintptr) uintptr {
	return maps.MemHash32(*(*uint32)(p), h)
}

//go:linkname memhash64 runtime.memhash64
func memhash64(p unsafe.Pointer, h uintptr) uintptr {
	return maps.MemHash64(*(*uint64)(p), h)
}

//go:linkname strhash runtime.strhash
func strhash(p unsafe.Pointer, h uintptr) uintptr {
	if p == nil {
		return maps.StrHash("", h)
	}
	return maps.StrHash(*(*string)(p), h)
}
