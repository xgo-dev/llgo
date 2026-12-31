//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc

package runtime

import (
	"unsafe"

	abi "github.com/xgo-dev/llgo/runtime/abi"
)

// Compile-time layout contracts for the fiber swap guard. The asm in
// _wrap/context_*.c hardcodes baremetalFiberContext's field offsets, so the
// contracts are enforced where every fiber-target build typechecks them.
// Each declaration is an array bound that must stay non-negative, so any
// drift fails the build instead of the firmware's first swap.
//
// The per-architecture frame geometry and guard margins are pinned in
// fiber_guard_layout_{riscv32,xtensa}.go.
//
// This package has no runnable `go test` under the fiber tags (the hosted
// clite declarations conflict at build, and the C linknames cannot resolve
// in a native test binary), which is why the contracts live as compile-time
// assertions rather than test assertions.
var (
	// baremetalFiberContext: sp@0, stackLo@4, stackHi@8 (uintptr is 4
	// bytes on the 32-bit fiber targets; the asm reads stackLo at offset 4).
	_ [unsafe.Offsetof(baremetalFiberContext{}.sp)]struct{}
	_ [unsafe.Offsetof(baremetalFiberContext{}.stackLo) - 4]struct{}
	_ [4 - unsafe.Offsetof(baremetalFiberContext{}.stackLo)]struct{}
	_ [unsafe.Offsetof(baremetalFiberContext{}.stackHi) - 8]struct{}
	_ [8 - unsafe.Offsetof(baremetalFiberContext{}.stackHi)]struct{}

	// The canary must never be zero (zero is the allocator's fill).
	_ [1 / fiberStackCanary]struct{}

	// The compiler's fixed-stack budget (stack size minus abi.FiberStackOverhead)
	// must leave at least the guard margin plus the initial swap frame above
	// the floor, or a budget-exact array would park on the canary.
	_ [abi.FiberStackOverhead - (fiberStackGuardMargin + fiberFrameSize)]struct{}
)
