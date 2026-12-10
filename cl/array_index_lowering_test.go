package cl

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"
)

func TestArrayIndexWithoutLoop(t *testing.T) {
	pkg, _, files := buildGoSSAPkg(t, `package foo
type A [64]byte
func zero(i int) byte { return A{}[i] }
func choose(a, b A, first bool, i int) byte {
	if first { a = b }
	return A(a)[i]
}
`)
	prog := newLLSSAProg(t)
	defer prog.Dispose()
	lowered, err := NewPackage(prog, pkg, files)
	if err != nil {
		t.Fatal(err)
	}
	zero := mustNamedFunction(t, lowered.Module(), "foo.zero").String()
	if !strings.Contains(zero, "ret i8 0") || !strings.Contains(zero, "PanicIndex") || strings.Contains(zero, "alloca [64 x i8]") {
		t.Fatalf("indexing a zero array must retain the bounds check and yield zero:\n%s", zero)
	}
	body := mustNamedFunction(t, lowered.Module(), "foo.choose").String()
	if !strings.Contains(body, "phi [64 x i8]") || strings.Count(body, "store [64 x i8]") != 1 {
		t.Fatalf("expected a single copy of the selected array before indexing:\n%s", body)
	}
}

func TestLargeBoxInRecoveringFunction(t *testing.T) {
	const src = `package foo
type Huge struct { data [1<<21]byte; ref *int }
func catch() { recover() }
func box(p *Huge) any {
	defer catch()
	return *p
}
`
	ir := llvmFunction(t, compileInterfaceBoxIR(t, src, ssa.InstantiateGenerics, nil, true), "foo.box")
	if !strings.Contains(ir, "store ptr %0,") || !strings.Contains(ir, "Typedmemmove") {
		t.Fatalf("boxing a pointer argument across defer must root its source before copying:\n%s", ir)
	}
}
