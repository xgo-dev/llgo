package dag_test

import (
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func binarySymbolNames(t *testing.T, binPath string) []string {
	t.Helper()
	if f, err := macho.Open(binPath); err == nil {
		defer f.Close()
		if f.Symtab == nil {
			t.Fatalf("macho %s has nil symtab", binPath)
		}
		out := make([]string, 0, len(f.Symtab.Syms))
		for _, s := range f.Symtab.Syms {
			out = append(out, s.Name)
		}
		return out
	}
	if f, err := elf.Open(binPath); err == nil {
		defer f.Close()
		syms, err := f.Symbols()
		if err != nil {
			t.Fatalf("elf %s symbols: %v", binPath, err)
		}
		out := make([]string, 0, len(syms))
		for _, s := range syms {
			out = append(out, s.Name)
		}
		return out
	}
	if f, err := pe.Open(binPath); err == nil {
		defer f.Close()
		out := make([]string, 0, len(f.Symbols))
		for _, s := range f.Symbols {
			out = append(out, s.Name)
		}
		return out
	}
	t.Fatalf("unsupported binary format for symbol inspection: %s", binPath)
	return nil
}

func TestE2E_ReflectMethodByNameAndBoundedIfacePruning(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	t.Run("MethodByNameFallback", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/rta_mbn\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import "reflect"

type Greeter struct {
	Prefix string
}

// HiddenExport is never called directly or via any interface; it must remain
// alive when reflect.Value.MethodByName / reflect.Type.MethodByName is reachable.
func (g *Greeter) HiddenExport(n int) string {
	if n == 7 {
		return g.Prefix + ":7"
	}
	return g.Prefix + ":other"
}

func main() {
	g := &Greeter{Prefix: "hi"}
	mv := reflect.ValueOf(g).MethodByName("HiddenExport")
	if !mv.IsValid() || mv.Kind() != reflect.Func || mv.Type().NumIn() != 1 || mv.Type().NumOut() != 1 {
		panic("Value.MethodByName returned invalid")
	}
	if reflect.ValueOf(g).MethodByName("NoSuchMethod").IsValid() {
		panic("Value.MethodByName unexpectedly found NoSuchMethod")
	}
	tm, ok := reflect.TypeOf(g).MethodByName("HiddenExport")
	if !ok || tm.Name != "HiddenExport" || tm.Type.NumIn() != 2 || tm.Type.NumOut() != 1 || tm.Func.Pointer() == 0 {
		panic("Type.MethodByName failed")
	}
	if _, ok := reflect.TypeOf(g).MethodByName("NoSuchMethod"); ok {
		panic("Type.MethodByName unexpectedly found NoSuchMethod")
	}
	println(tm.Name, tm.Type.NumIn(), tm.Type.NumOut(), mv.IsValid())
}
`)
		outBin := filepath.Join(t.TempDir(), "rta_mbn")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "HiddenExport 2 1 true" {
			t.Fatalf("output = %q, want %q", got, "HiddenExport 2 1 true")
		}
	})

	t.Run("BoundedIfaceAndImplementsWithoutMethodByName", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/rta_bounded\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import "reflect"

type IntCloner interface {
	Clone() int
}

type Good struct{ V int }

func (g *Good) Clone() int { return g.V * 2 }
func (g *Good) DeadMethod() int { return 999 }

type Other struct{ S string }

// Same method name as IntCloner.Clone, but incompatible signature.
func (o *Other) Clone() string { return o.S + "!" }

func checkAny(x any) (int, bool) {
	if c, ok := x.(IntCloner); ok {
		return c.Clone(), true
	}
	return 0, false
}

func main() {
	g := &Good{V: 21}
	o := &Other{S: "nope"}

	if v, ok := checkAny(g); !ok || v != 42 {
		panic("dynamic assert *Good -> IntCloner failed")
	}
	if _, ok := checkAny(o); ok {
		panic("dynamic assert *Other -> IntCloner unexpectedly succeeded")
	}

	icType := reflect.TypeFor[IntCloner]()
	if !reflect.TypeOf(g).Implements(icType) {
		panic("reflect.TypeOf(*Good).Implements(IntCloner) = false")
	}
	if reflect.TypeOf(o).Implements(icType) {
		panic("reflect.TypeOf(*Other).Implements(IntCloner) = true")
	}
	println("bounded-ok", 42)
}
`)
		outBin := filepath.Join(t.TempDir(), "rta_bounded")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "bounded-ok 42" {
			t.Fatalf("output = %q, want %q", got, "bounded-ok 42")
		}
	})
}

func TestE2E_DynamicShadowStackGCAndCoroResumeSoundness(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/gc_shadow_e2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "runtime"

type Node struct {
	Tag int
	Msg string
}

//go:noinline
func makeNode(tag int) *Node {
	b := []byte{'n', byte('0' + tag%10)}
	return &Node{Tag: tag, Msg: string(b)}
}

//go:noinline
func multiLiveAcrossGC(ch chan int, early bool) int {
	n0 := makeNode(0)
	if early {
		return n0.Tag
	}
	n1 := makeNode(1)
	n2 := makeNode(2)
	n3 := makeNode(3)
	n4 := makeNode(4)
	n5 := makeNode(5)
	n6 := makeNode(6)
	n7 := makeNode(7)

	runtime.GC()
	// Allocate garbage to overwrite freed memory if any root was dropped.
	for i := 0; i < 64; i++ {
		_ = makeNode(100 + i)
	}
	runtime.GC()

	v := <-ch
	runtime.GC()
	return v + n0.Tag + n1.Tag + n2.Tag + n3.Tag + n4.Tag + n5.Tag + n6.Tag + n7.Tag +
		len(n0.Msg) + len(n7.Msg)
}

func main() {
	ch := make(chan int)
	go func() {
		runtime.GC()
		ch <- 10
	}()
	a := multiLiveAcrossGC(ch, true)
	b := multiLiveAcrossGC(ch, false)
	if a != 0 || b != 10+28+4 {
		panic("unexpected GC/coro result")
	}
	println("gc-coro-ok", a, b)
}
`)
	outBin := filepath.Join(t.TempDir(), "gc_shadow_e2e")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OutputPath: outBin,
		OptLevel:   build.OptO2,
	}, "."); err != nil {
		t.Fatalf("drv.Build: %v", err)
	}
	if got := runNativeBinary(t, outBin); got != "gc-coro-ok 0 42" {
		t.Fatalf("output = %q, want %q", got, "gc-coro-ok 0 42")
	}
}

func TestE2E_ReflectNumMethodAndPrunedBodies(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	t.Run("NumMethodValuePointerAndPrunedDeadBody", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/rta_nummethod\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import "reflect"

type Pair struct {
	V int
}

//go:noinline
func (p Pair) Alpha(ch chan int) int {
	return p.V + <-ch
}

//go:noinline
func (p Pair) Beta() int {
	return p.V + 2
}

//go:noinline
func (p Pair) hidden() int {
	return p.V + 3
}

type Mixed struct {
	V int
}

//go:noinline
func (m Mixed) ValOne() int {
	return m.V + 1
}

//go:noinline
func (m Mixed) ValTwo() int {
	return m.V + 2
}

//go:noinline
func (m *Mixed) PtrOnly(ch chan int) int {
	return m.V + <-ch
}

//go:noinline
func (m *Mixed) unexportedPtr() int {
	return m.V + 4
}

func main() {
	var p Pair
	tp := reflect.TypeOf(p).NumMethod()
	vp := reflect.ValueOf(p).NumMethod()
	tpp := reflect.TypeOf(&p).NumMethod()
	vpp := reflect.ValueOf(&p).NumMethod()

	var m Mixed
	tm := reflect.TypeOf(m).NumMethod()
	vm := reflect.ValueOf(m).NumMethod()
	tpm := reflect.TypeOf(&m).NumMethod()
	vpm := reflect.ValueOf(&m).NumMethod()

	println(tp, vp, tpp, vpp, tm, vm, tpm, vpm)
}
`)
		outBin := filepath.Join(t.TempDir(), "rta_nummethod")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "2 2 2 2 2 2 3 3" {
			t.Fatalf("NumMethod output = %q, want %q", got, "2 2 2 2 2 2 3 3")
		}

		// Calling NumMethod() alone must NOT retain uncalled method bodies or
		// synthesize coroutine $resume state machines for dead methods.
		syms := binarySymbolNames(t, outBin)
		sawMain := false
		for _, sym := range syms {
			if strings.Contains(sym, "main.main") {
				sawMain = true
			}
			for _, forbidden := range []string{
				"Pair).Alpha",
				"Pair).Beta",
				"Pair).hidden",
				"Mixed).ValOne",
				"Mixed).ValTwo",
				"Mixed).PtrOnly",
				"Mixed).unexportedPtr",
			} {
				if strings.Contains(sym, forbidden) {
					t.Fatalf("dead uncalled method symbol %q was retained when only NumMethod() was called", sym)
				}
			}
		}
		if !sawMain {
			t.Fatalf("symbol table inspection did not find main.main in %s", outBin)
		}
	})

	t.Run("MethodByNameRemainsCallable", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/rta_mbn_call\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import "reflect"

type Calc struct {
	Base int
}

//go:noinline
func (c *Calc) Add(x int) int {
	return c.Base + x
}

//go:noinline
func (c *Calc) Mul(x int) int {
	return c.Base * x
}

func (c *Calc) hidden() int { return -1 }

func main() {
	c := &Calc{Base: 10}
	rt := reflect.TypeOf(c)
	rv := reflect.ValueOf(c)
	n1 := rt.NumMethod()
	n2 := rv.NumMethod()
	res := rv.MethodByName("Add").Call([]reflect.Value{reflect.ValueOf(32)})
	println(n1, n2, res[0].Int())
}
`)
		outBin := filepath.Join(t.TempDir(), "rta_mbn_call")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "2 2 42" {
			t.Fatalf("output = %q, want %q", got, "2 2 42")
		}
	})

	t.Run("InterfaceNumMethod", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/rta_iface_nm\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import "reflect"

type TwoIface interface {
	One()
	Two() int
}

type MixedIface interface {
	Pub() int
	priv() int
}

type impl struct{}

func (impl) One()     {}
func (impl) Two() int { return 2 }

func main() {
	nEmpty := reflect.TypeOf((*any)(nil)).Elem().NumMethod()
	nTwo := reflect.TypeOf((*TwoIface)(nil)).Elem().NumMethod()
	nMixed := reflect.TypeOf((*MixedIface)(nil)).Elem().NumMethod()
	var x TwoIface = impl{}
	nVal := reflect.ValueOf(&x).Elem().NumMethod()
	println(nEmpty, nTwo, nMixed, nVal)
}
`)
		outBin := filepath.Join(t.TempDir(), "rta_iface_nm")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "0 2 2 2" {
			t.Fatalf("interface NumMethod output = %q, want %q", got, "0 2 2 2")
		}
	})

	t.Run("CrossPackageNumMethodPrunesForeignDeadBodies", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/rta_cross_nm\n\ngo 1.24\n")
		writeTestFile(t, modDir, "lib/lib.go", `package lib

type Remote struct {
	N int
}

//go:noinline
func (r Remote) First(ch chan int) int { return r.N + <-ch }

//go:noinline
func (r Remote) Second() int { return r.N + 2 }

//go:noinline
func (r *Remote) ThirdPtr(ch chan int) int { return r.N + <-ch }

//go:noinline
func (r *Remote) secret() int { return r.N + 9 }
`)
		writeTestFile(t, modDir, "main.go", `package main

import (
	"example.com/rta_cross_nm/lib"
	"reflect"
)

func main() {
	var r lib.Remote
	println(
		reflect.TypeOf(r).NumMethod(),
		reflect.ValueOf(r).NumMethod(),
		reflect.TypeOf(&r).NumMethod(),
		reflect.ValueOf(&r).NumMethod(),
	)
}
`)
		outBin := filepath.Join(t.TempDir(), "rta_cross_nm")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "2 2 3 3" {
			t.Fatalf("cross-package NumMethod output = %q, want %q", got, "2 2 3 3")
		}
		syms := binarySymbolNames(t, outBin)
		sawMain := false
		for _, sym := range syms {
			if strings.Contains(sym, "main.main") {
				sawMain = true
			}
			for _, forbidden := range []string{"Remote).First", "Remote).Second", "Remote).ThirdPtr", "Remote).secret"} {
				if strings.Contains(sym, forbidden) {
					t.Fatalf("foreign dead method %q retained when only NumMethod() was called", sym)
				}
			}
		}
		if !sawMain {
			t.Fatalf("symbol table inspection did not find main.main in %s", outBin)
		}
	})
}
