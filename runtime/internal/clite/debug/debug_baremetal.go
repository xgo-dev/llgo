//go:build baremetal

package debug

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

type Info struct {
	Fname *c.Char
	Fbase c.Pointer
	Sname *c.Char
	Saddr c.Pointer
}

// Freestanding targets have no symbol table or stack unwinder: Address and
// Addrinfo report "unavailable" (like the wasm stub), so symbolization
// helpers fall back to their cached/embedded tables instead of panicking.
func Address() unsafe.Pointer {
	return nil
}

func Addrinfo(addr unsafe.Pointer, info *Info) c.Int {
	_, _ = addr, info
	return 0
}

// Symbol lookup is unavailable on freestanding targets.
func Symbol(_ *c.Char) unsafe.Pointer { return nil }

type Frame struct {
	PC     uintptr
	Offset uintptr
	SP     unsafe.Pointer
	Name   string
}

// StackTrace reports no frames: there is no CFI/FP chain to walk on the
// baremetal targets, so runtime.Callers returns 0 and callers such as
// net/http's ServeMux.Handle degrade to "unknown location". Fatal panics
// still get the heuristic stack-scan report in earlypanic_baremetal.go.
func StackTrace(skip int, fn func(fr *Frame) bool) {
	_, _ = skip, fn
}

// PrintStack has no symbol names to print; fatal paths use the early-panic
// report instead.
func PrintStack(skip int) {
	_ = skip
}
