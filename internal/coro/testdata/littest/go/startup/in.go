// LITTEST: POST-ABI linux/amd64
package main

import "unsafe"

//llgo:cdecl
type entryFunc func(unsafe.Pointer) unsafe.Pointer

//llgo:cdecl
type codeFunc func(unsafe.Pointer)

type record struct {
	code codeFunc
	arg  unsafe.Pointer
}

//go:linkname allocRoot github.com/xgo-dev/llgo/runtime/internal/runtime.AllocRoot
func allocRoot(size uintptr) unsafe.Pointer

//go:linkname newProc github.com/xgo-dev/llgo/runtime/internal/runtime.NewProc
func newProc(entry entryFunc, p unsafe.Pointer)

//go:linkname asm llgo.asm
func asm(instruction string)

func ordinary()                {}
func sleeper(p unsafe.Pointer) {}

func optimized(p unsafe.Pointer) unsafe.Pointer {
	r := (*record)(p)
	r.code(r.arg)
	return nil
}

func overlap(p unsafe.Pointer) unsafe.Pointer {
	r := (*record)(p)
	r.code(nil)
	return nil
}

func otherAsm()       { asm("nop") }
func invoke(f func()) { f() }

func main() {
	go ordinary()

	r := (*record)(allocRoot(unsafe.Sizeof(record{})))
	r.code = sleeper
	r.arg = nil
	newProc(optimized, unsafe.Pointer(r))

	bad := (*record)(allocRoot(unsafe.Sizeof(record{})))
	bad.code = sleeper
	*(*byte)(unsafe.Add(unsafe.Pointer(bad), 1)) = 0
	newProc(overlap, unsafe.Pointer(bad))
}

// ROOTS: roots = 3{{$}}
// ROOTS: @main.optimized root=true color=01
// ROOTS-NEXT: in={{[0-9]+}} out=1 unresolved=0
// ROOTS-NEXT: -> main.sleeper
// ROOTS: @main.ordinary root=false
// ROOTS-NEXT: in=1 out=0 unresolved=0
// ROOTS: @main.otherAsm root=false
// ROOTS-NEXT: in=0 out=0 unresolved=1
// ROOTS: @main.overlap root=true color=01
// ROOTS-NEXT: in=0 out=0 unresolved=1
// ROOTS: @main.sleeper root=false
// ROOTS-NEXT: in=1 out=0 unresolved=0
// ROOTS: @main._llgo_routine{{.*}} root=true color=01
// ROOTS-NEXT: in={{[0-9]+}} out=1 unresolved=0
// ROOTS-NEXT: -> main.ordinary
