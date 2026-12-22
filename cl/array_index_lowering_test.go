package cl

import (
	"strings"
	"testing"

	llssa "github.com/xgo-dev/llgo/ssa"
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

func TestHeapArraySnapshotRootLifetime(t *testing.T) {
	const src = `package fixture
type Big [65553]byte
func consume(int, byte) bool
func after()
func during()
func stopped()
func next()
func skip() bool
func repeat(p *Big) {
	for {
		next()
		saved := *p
		if skip() { continue }
		for i, v := range saved { consume(i, v); break }
	}
}
func scan(p *Big, skip bool) {
	if !skip {
		for i, v := range *p {
			if i == 3 { stopped(); return }
			if i & 1 == 0 { during(); continue }
			if consume(i, v) { break }
		}
	}
	after()
}
func index(p *Big, i int) byte {
	v := Big(*p)[i]
	after()
	return v
}
func twice(a, b Big, i int) byte {
	if i < 0 { a = b }
	x := Big(a)[i]
	during()
	y := Big(a)[i+1]
	after()
	return x+y
}
func mixed(p *Big) Big {
	saved := *p
	for i, v := range saved { if consume(i, v) { break } }
	after()
	return saved
}`
	target := llssa.Target{GOOS: "wasip1", GOARCH: "wasm", WasmProfile: "w32"}
	ir := compileInterfaceBoxIR(t, src, ssa.InstantiateGenerics, &target, true)
	for _, tc := range []struct {
		function, marker string
		clear            bool
	}{
		{"repeat", "next", true},
		{"scan", "during", false},
		{"scan", "stopped", true},
		{"scan", "after", true},
		{"index", "after", true},
		{"twice", "during", false},
		{"twice", "after", true},
		{"mixed", "after", false},
	} {
		body := llvmFunction(t, ir, "fixture."+tc.function)
		before, _, found := strings.Cut(body, "call void @fixture."+tc.marker+"()")
		if !found {
			t.Fatalf("%s lost call to %s", tc.function, tc.marker)
		}
		before = strings.TrimSpace(before)
		line := strings.TrimSpace(before[strings.LastIndexByte(before, '\n')+1:])
		if strings.HasPrefix(line, "store ptr null, ptr ") != tc.clear {
			t.Fatalf("%s before %s: want clear=%v, got %q", tc.function, tc.marker, tc.clear, line)
		}
	}
}
