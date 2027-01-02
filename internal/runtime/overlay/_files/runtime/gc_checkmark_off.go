//go:build llgo && (!llgo_gc_checkmark || (embedded && gc_nogc))

package runtime

import "unsafe"

// Zero-overhead stubs for the GC debug checkmark verifier in default builds
// (without -tags=llgo_gc_checkmark) and no-GC bare-metal targets.
// gcCheckmarkEnabled is an untyped false constant so all guarded call sites
// fold away completely before codegen with zero globals and zero instructions.

const gcCheckmarkEnabled = false

const (
	gcCheckEdgeTyped        uint8 = 1
	gcCheckEdgeConservative uint8 = 2
)

const (
	gcCheckRootUnknown      uint8 = 0
	gcCheckRootM            uint8 = 1
	gcCheckRootShadowStack  uint8 = 2
	gcCheckRootCoroFrame    uint8 = 3
	gcCheckRootSchedG       uint8 = 4
	gcCheckRootGlobal       uint8 = 5
	gcCheckRootRuntimeTable uint8 = 6
	gcCheckRootFinalizer    uint8 = 7
	gcCheckRootPinner       uint8 = 8
	gcCheckRootExtThread    uint8 = 9
	gcCheckRootStackObj     uint8 = 10
)

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkActive() bool { return false }

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkVerifySTW() {}

//go:nosplit
func gcCheckmarkCycles() uint64 { return 0 }

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkSetRoot(kind uint8, parent uintptr) { _, _ = kind, parent }

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookShade(ptr unsafe.Pointer) { _ = ptr }

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookMarkOnly(ptr unsafe.Pointer) { _ = ptr }

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookRangeWords(base unsafe.Pointer, size uintptr) { _, _ = base, size }

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookMaskWords(base unsafe.Pointer, ptrData uintptr, ptrMask *byte, maskBytes uintptr) {
	_, _, _, _ = base, ptrData, ptrMask, maskBytes
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookShadowStack(top *shadowFrame) { _ = top }

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookCoroFrameChain(root unsafe.Pointer) { _ = root }

//go:nosplit
func rtGCCheckmarkEnabled() bool { return false }

//go:nosplit
func rtGCCheckmarkCycles() uint64 { return 0 }

//go:nosplit
func rtGCCheckmarkReadStats(cycles, objectsVisited, typedEdges, conservativeEdges, violations *uint64) {
	if cycles != nil {
		*cycles = 0
	}
	if objectsVisited != nil {
		*objectsVisited = 0
	}
	if typedEdges != nil {
		*typedEdges = 0
	}
	if conservativeEdges != nil {
		*conservativeEdges = 0
	}
	if violations != nil {
		*violations = 0
	}
}
