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

// memhash delegates to internal/runtime/maps hashing for hash/maphash.
//
//go:linkname memhash runtime.memhash
func memhash(p unsafe.Pointer, h, s uintptr) uintptr {
	return maps.MemHash(p, h, s)
}
