package cl_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cl/cltest"
	llssa "github.com/xgo-dev/llgo/ssa"
)

func TestCompileLargeSnapshotGCRoots(t *testing.T) {
	for _, tc := range []struct {
		name   string
		size   int
		goarch string
		root   bool
	}{
		{"native at CanSSA size", 32, "", false},
		{"native above CanSSA array", 33, "", false},
		{"native 4KiB array", 4096, "", true},
		{"native sret threshold", 65536, "", true},
		{"wasm at CanSSA size", 32, "wasm", false},
		{"wasm above CanSSA array", 33, "wasm", false},
		{"wasm 4KiB array", 4096, "wasm", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf(`package main
var sink [%d]byte
func keep(live *int, source *[%d]byte) *int {
    sink = *source
    return live
}
`, tc.size, tc.size)
			ir := cltest.CompileIREx(t, src, "snapshot.go", false, func(prog llssa.Program) {
				prog.EnableGCRoots(true)
				if tc.goarch != "" {
					prog.Target().GOARCH = tc.goarch
				}
			})
			if got := strings.Contains(ir, "@llvm_gc_root_chain"); got != tc.root {
				t.Fatalf("snapshot root frame = %v, want %v:\n%s", got, tc.root, ir)
			}
			if tc.root && !strings.Contains(ir, "[2 x ptr]") {
				t.Fatalf("snapshot did not root both the live value and source:\n%s", ir)
			}
		})
	}
}

func TestArrayIndexSnapshotGCRoots(t *testing.T) {
	for _, tc := range []struct{ name, arguments, init, array string }{
		{"parameter", "a Big", "", "a"},
		{"field", "s struct{ a Big }", "", "Holder(s).a"},
		{"phi", "a, b Big, cond bool", "if cond { a = b }", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf(`package main
type Big [65537]byte
type Holder struct{ a Big }
func keep(live *int, skip bool, %s) *int {
	%s
	if skip { return nil }
	for _, v := range %s {
		if v != 0 { return nil }
	}
	return live
}
`, tc.arguments, tc.init, tc.array)
			ir := cltest.CompileIREx(t, src, "array_roots.go", false, func(p llssa.Program) {
				p.EnableGCRoots(true)
			})
			root := strings.Index(ir, "store ptr %0,")
			alloc := strings.Index(ir, `call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocAtomicU"`)
			guard := strings.Index(ir, "br i1 %1,")
			loop := strings.Index(ir, "phi i64")
			if guard < 0 || alloc < guard || loop < alloc {
				t.Fatalf("array snapshot should allocate after the guard and before the range loop:\n%s", ir)
			}
			if root < 0 || alloc < root {
				t.Fatalf("pointer live across array snapshot was not rooted before allocation:\n%s", ir)
			}
		})
	}
}

func TestBorrowedArrayIndexGCRoot(t *testing.T) {
	// Exhaust the stack budget so the local array of two pointers is placed
	// on the heap. The loop borrows its address across the call to tick.
	const src = `package main
//go:noescape
func reserve(*[65536]byte)
func tick()
func run(p, q *int) (sum int) {
	reserve(new([65536]byte))
	a := [2]*int{p, q}
	for _, v := range a {
		tick()
		if v != nil { sum++ }
	}
	return
}`
	ir := cltest.CompileIREx(t, src, "borrowed_array.go", false, func(p llssa.Program) {
		p.EnableGCRoots(true)
	})
	var backing string
	for _, line := range strings.Split(ir, "\n") {
		if id, _, ok := strings.Cut(line, ` = call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocZ"(`); ok {
			backing = strings.TrimSpace(id)
		} else if backing != "" && strings.Contains(line, "store ptr "+backing+", ptr ") {
			return
		}
	}
	t.Fatalf("borrowed heap array was not published as a GC root:\n%s", ir)
}

func TestCompileDirectGCRoots(t *testing.T) {
	const src = `package main

func use(*int)

func keep(p *int) *int {
	use(p)
	return p
}

func choose(cond bool, a, b *int) *int {
	var p *int
	if cond {
		p = a
	} else {
		p = b
	}
	use(p)
	return p
}
`
	ir := cltest.CompileIREx(t, src, "gcroot.go", false, func(prog llssa.Program) {
		prog.EnableGCRoots(true)
	})
	if !strings.Contains(ir, `@llvm_gc_root_chain`) {
		t.Fatalf("compiler-maintained root is missing:\n%s", ir)
	}
	if strings.Contains(ir, `llvm.gcroot`) || strings.Contains(ir, `gc "shadow-stack"`) {
		t.Fatalf("compiler emitted roots that still require backend lowering:\n%s", ir)
	}
	if !strings.Contains(ir, `store ptr %0`) {
		t.Fatalf("pointer parameter was not published:\n%s", ir)
	}
}

func TestCompileAggregateGCRoots(t *testing.T) {
	const src = `package main

type holder struct {
	p *int
	s []byte
	text string
	any any
	fn func()
	array [2]*int
}

func useHolder(holder)

func keep(h holder) holder {
	useHolder(h)
	return h
}
`
	ir := cltest.CompileIREx(t, src, "gcroot_aggregate.go", false, func(prog llssa.Program) {
		prog.EnableGCRoots(true)
	})
	if !strings.Contains(ir, `[7 x ptr]`) {
		t.Fatalf("aggregate did not emit one seven-root frame:\n%s", ir)
	}
}

func TestCompileThreadLocalGCRoots(t *testing.T) {
	const src = `package main

func use(*int)

func keep(p *int) *int {
	use(p)
	return p
}
`
	ir := cltest.CompileIREx(t, src, "gcroot_tls.go", false, func(prog llssa.Program) {
		prog.EnableGCRoots(true)
		prog.EnableThreadLocalGCRoots(true)
	})
	for _, want := range []string{
		`thread_local`,
		`github.com/xgo-dev/llgo/runtime/internal/gcroot.currentRootChain`,
		`github.com/xgo-dev/llgo/runtime/internal/gcroot.sjljReplaying`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("thread-local compiler roots missing %q:\n%s", want, ir)
		}
	}
	if strings.Contains(ir, `@llvm_gc_root_chain`) || strings.Contains(ir, `@llvm_gc_root_sjlj_replaying`) {
		t.Fatalf("thread-local roots also emitted single-worker state:\n%s", ir)
	}
}

func TestCompileGCRootsDisabled(t *testing.T) {
	const src = `package main

func keep(p *int) *int { return p }
`
	ir := cltest.CompileIREx(t, src, "gcroot_disabled.go", false, nil)
	if strings.Contains(ir, `llvm_gc_root_chain`) || strings.Contains(ir, `llvm.gcroot`) ||
		strings.Contains(ir, `gc "shadow-stack"`) {
		t.Fatalf("disabled GC roots changed ordinary code:\n%s", ir)
	}
}

func TestCompileGCRootPlanning(t *testing.T) {
	const pure = `package main
func keep(p *int) *int { return p }
`
	ir := cltest.CompileIREx(t, pure, "gcroot_pure.go", false, func(prog llssa.Program) {
		prog.EnableGCRoots(true)
	})
	if strings.Contains(ir, `llvm_gc_root_chain`) || strings.Contains(ir, `llvm.gcroot`) ||
		strings.Contains(ir, `gc "shadow-stack"`) {
		t.Fatalf("function without a safepoint emitted roots:\n%s", ir)
	}

	const allocating = `package main
func keep(p *int, n int) *int {
	_ = make([]byte, n)
	return p
}
`
	ir = cltest.CompileIREx(t, allocating, "gcroot_allocating.go", false, func(prog llssa.Program) {
		prog.EnableGCRoots(true)
	})
	if !strings.Contains(ir, `[1 x ptr]`) {
		t.Fatalf("pointer live across allocation did not emit one root:\n%s", ir)
	}

	const closure = `package main
func use(*int)
func keep(p *int) func() {
	return func() { use(p) }
}
`
	ir = cltest.CompileIREx(t, closure, "gcroot_closure.go", false, func(prog llssa.Program) {
		prog.EnableGCRoots(true)
	})
	if !strings.Contains(ir, `@llvm_gc_root_chain`) {
		t.Fatalf("closure context live across a call was not rooted:\n%s", ir)
	}
}

func TestCompileFunctionAddressIsNotHeapRoot(t *testing.T) {
	const src = `package main

import "unsafe"

//go:linkname funcAddr llgo.funcAddr
func funcAddr(any) unsafe.Pointer

func target() {}
func use(unsafe.Pointer)

func keep() {
	address := funcAddr(target)
	use(address)
}
`
	cltest.CompileIREx(t, src, "gcroot_funcaddr.go", false, func(prog llssa.Program) {
		prog.EnableGCRoots(true)
		prog.EnableCooperativeSafepoints(true)
	})
}
