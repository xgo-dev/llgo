//go:build llgo && baremetal

// On bare metal the runtime overlay provides runtime.mapaccess*, mapassign*
// and mapdelete* itself (the standalone freestanding map implementation in
// runtime/freestanding.go), so the swissmap package's bridge files
// (runtime.go, runtime_fast32.go, runtime_fast64.go, runtime_faststr.go) are
// removed by the platformOverlays Delete list: their //go:linkname pushes of
// the same runtime.map* symbols would collide with it. This file keeps the
// external helper declarations the rest of the swissmap package (used by
// reflect for maps.Map and maps.Iter) needs from the runtime.

package maps

import (
	"internal/abi"
	"unsafe"
)

// Functions below pushed from runtime.

//go:linkname fatal
func fatal(s string)

//go:linknamestd bootstrapRand runtime.bootstrapRand
func bootstrapRand() uint64

//go:linkname rand
func rand() uint64

//go:linkname typedmemmove
func typedmemmove(typ *abi.Type, dst, src unsafe.Pointer)

//go:linkname typedmemclr
func typedmemclr(typ *abi.Type, ptr unsafe.Pointer)

//go:linkname newarray
func newarray(typ *abi.Type, n int) unsafe.Pointer

//go:linkname newobject
func newobject(typ *abi.Type) unsafe.Pointer

// Pushed from runtime in order to use runtime.plainError
//
//go:linkname errNilAssign
var errNilAssign error

//go:linkname zeroVal runtime.zeroVal
var zeroVal [abi.ZeroValSize]byte
