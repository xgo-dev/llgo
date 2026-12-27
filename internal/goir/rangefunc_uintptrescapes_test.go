package goir_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestRangeFuncYieldStateMachineGuards(t *testing.T) {
	src := `package rfcheck

func seq(yield func(int) bool) {
	yield(1)
	yield(2)
}

func Run() int {
	for v := range seq {
		if v == 1 {
			break
		}
	}
	return 0
}
`
	pkg := buildGoIRPkg(t, "example.com/rfcheck", src, nil)
	fn := pkg.Func("example.com/rfcheck.Run")
	if !fn.Valid() {
		t.Fatal("missing example.com/rfcheck.Run")
	}

	var yieldFn goir.Func
	for fi := range pkg.NumFuncs() {
		cand := pkg.FuncAt(fi)
		if strings.Contains(cand.Sym(), "Run$rangefunc") {
			yieldFn = cand
			break
		}
	}
	if !yieldFn.Valid() {
		t.Fatal("missing synthesized range-over-func yield closure")
	}

	panicCalls := 0
	for bi := range yieldFn.NumBlocks() {
		b := yieldFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == "runtime.rtRuntimeErrorPanic" {
				panicCalls++
			}
		}
	}
	if panicCalls < 3 {
		t.Fatalf("expected state-machine panic guards in yield closure, got %d rtRuntimeErrorPanic calls:\n%s", panicCalls, yieldFn.String())
	}

	runPanicCalls := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == "runtime.rtRuntimeErrorPanic" {
				runPanicCalls++
			}
		}
	}
	if runPanicCalls == 0 {
		t.Fatalf("expected missing-panic guard after iterator return in Run:\n%s", fn.String())
	}
}

func TestUintptrEscapesAsyncAndMethodExpr(t *testing.T) {
	src := `package uesc

import "unsafe"

type Inner struct{}

//go:noinline
//go:uintptrescapes
func (Inner) Keep(p uintptr) {}

type Outer struct {
	Inner
}

//go:noinline
//go:uintptrescapes
func sink(p uintptr) {}

func Deferred(x *int) {
	defer sink(uintptr(unsafe.Pointer(x)))
}

func Spawned(x *int) {
	go sink(uintptr(unsafe.Pointer(x)))
}

func MethodExprCall(o Outer, x *int) {
	Outer.Keep(o, uintptr(unsafe.Pointer(x)))
}
`
	pkg := buildGoIRPkg(t, "example.com/uesc", src, nil)

	checkAsyncThunkKeepAlive := func(callerSym string, expectedOp goir.Op) {
		t.Helper()
		fn := pkg.Func(callerSym)
		if !fn.Valid() {
			t.Fatalf("missing %s", callerSym)
		}
		var thunkSym string
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == expectedOp {
					thunkSym = v.SymName()
				}
			}
		}
		if thunkSym == "" || thunkSym == "example.com/uesc.sink" {
			t.Fatalf("%s: expected synthesized keepalive thunk for %s, got %q", callerSym, expectedOp, thunkSym)
		}
		thunk := pkg.Func(thunkSym)
		if !thunk.Valid() {
			t.Fatalf("missing synthesized thunk %s", thunkSym)
		}
		sawKeepAlive := false
		for bi := range thunk.NumBlocks() {
			b := thunk.BlockAt(bi)
			for vi := range b.NumValues() {
				if b.Value(vi).Op() == goir.OpKeepAlive {
					sawKeepAlive = true
				}
			}
		}
		if !sawKeepAlive {
			t.Fatalf("thunk %s missing OpKeepAlive:\n%s", thunkSym, thunk.String())
		}
	}

	checkAsyncThunkKeepAlive("example.com/uesc.Deferred", goir.OpDeferPush)
	checkAsyncThunkKeepAlive("example.com/uesc.Spawned", goir.OpGoSpawn)

	mfn := pkg.Func("example.com/uesc.MethodExprCall")
	if !mfn.Valid() {
		t.Fatal("missing MethodExprCall")
	}
	sawKeepAlive := false
	for bi := range mfn.NumBlocks() {
		b := mfn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpKeepAlive {
				sawKeepAlive = true
			}
		}
	}
	if !sawKeepAlive {
		t.Fatalf("MethodExprCall missing OpKeepAlive:\n%s", mfn.String())
	}

	sawExprWrapper := false
	for fi := range pkg.NumFuncs() {
		f := pkg.FuncAt(fi)
		if strings.HasSuffix(f.Sym(), "$expr") && strings.Contains(f.Sym(), "Outer") {
			sawExprWrapper = true
			if !f.HasUintptrEscapes() {
				t.Fatalf("method expression wrapper %s missing PolicyUintptrEscapes", f.Sym())
			}
		}
	}
	if !sawExprWrapper {
		t.Fatal("expected synthesized Outer.Keep$expr wrapper")
	}
}
