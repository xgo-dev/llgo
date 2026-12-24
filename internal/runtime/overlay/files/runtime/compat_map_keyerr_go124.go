//go:build llgo && !freestanding && !go1.25

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Go 1.24 internal/runtime/maps.mapKeyError hook (inlined in internal/runtime/maps in Go 1.25+).
//
//go:linkname mapsKeyError internal/runtime/maps.mapKeyError
func mapsKeyError(t *abi.SwissMapType, p unsafe.Pointer) error {
	_ = p
	if t != nil && t.Key != nil && t.Key.Equal == nil {
		return plainError("hash of unhashable type " + sysTypeString(unsafe.Pointer(t.Key)))
	}
	return nil
}
