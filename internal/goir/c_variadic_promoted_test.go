package goir_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

func TestPromotedCVariadicMethodForwarding(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	const depPath = "example.com/cvarbase"
	const depSrc = `package cvarbase

type Pair struct {
	A, B int32
}

type BigBase struct {
	Data [20]int32
}

type EmptyBase struct{}

//llgo:link Pair.Printf C.pair_printf
func (p Pair) Printf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

//llgo:link (*Pair).PtrPrintf C.pair_ptr_printf
func (p *Pair) PtrPrintf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

//llgo:link BigBase.BigPrintf C.big_printf
func (b BigBase) BigPrintf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

//llgo:link EmptyBase.EmptyPrintf C.empty_printf
func (e EmptyBase) EmptyPrintf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }
`

	const mainSrc = `package main

import "example.com/cvarbase"

type LocalBase struct {
	X, Y int32
}

//llgo:link LocalBase.Log C.local_log
func (b LocalBase) Log(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

//llgo:link (*LocalBase).PtrLog C.local_ptr_log
func (b *LocalBase) PtrLog(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

type WrapVal struct {
	Pad int64
	LocalBase
}

type WrapPtr struct {
	Pad int64
	*LocalBase
}

type Mid struct {
	Tag int32
	LocalBase
}

type Outer struct {
	Head int64
	*Mid
}

type CrossWrap struct {
	Pad int64
	cvarbase.Pair
}

type BigWrap struct {
	Pad int64
	cvarbase.BigBase
}

type EmptyWrap struct {
	cvarbase.EmptyBase
}

func makeWrapVal() WrapVal { return WrapVal{} }

func makeFmtArgs(fmt *byte, a int32, b float32) (*byte, int32, float32) {
	return fmt, a, b
}

func CallPromotedMethodVal(w WrapVal, wp WrapPtr, o Outer, fmt *byte, a int32, f float32) int32 {
	r := w.Log(fmt, a, f)
	r += (&w).Log(fmt, a)
	r += makeWrapVal().Log(fmt, a, f)
	r += wp.Log(fmt, a, f)
	r += wp.PtrLog(fmt, a, f)
	r += o.Log(fmt, a, f)
	r += o.PtrLog(fmt, a, f)
	return r
}

func CallPromotedMethodExpr(w WrapVal, wp WrapPtr, o Outer, b LocalBase, fmt *byte, a int32, f float32) int32 {
	r := WrapVal.Log(w, fmt, a, f)
	r += (*WrapVal).Log(&w, fmt, a, f)
	r += (*WrapVal).PtrLog(&w, fmt, a, f)
	r += WrapPtr.Log(wp, fmt, a, f)
	r += WrapPtr.PtrLog(wp, fmt, a, f)
	r += (*WrapPtr).PtrLog(&wp, fmt, a, f)
	r += (*LocalBase).Log(&b, fmt, a, f)
	r += Outer.Log(o, fmt, a, f)
	r += (*Outer).PtrLog(&o, fmt, a, f)
	return r
}

func CallTupleForward(w WrapVal, fmt *byte, a int32, f float32) int32 {
	return w.Log(makeFmtArgs(fmt, a, f))
}

func CallCrossPackageAndAggregates(cw CrossWrap, bw BigWrap, ew EmptyWrap, fmt *byte, arg cvarbase.Pair, n int32) int32 {
	r := cw.Printf(fmt, arg, n)
	r += CrossWrap.Printf(cw, fmt, arg, n)
	r += (*CrossWrap).PtrPrintf(&cw, fmt, arg, n)
	r += bw.BigPrintf(fmt, arg, n)
	r += BigWrap.BigPrintf(bw, fmt, arg, n)
	r += ew.EmptyPrintf(fmt, n)
	r += EmptyWrap.EmptyPrintf(ew, fmt, n)
	return r
}

func CallWrapPtrNilCheck(wp WrapPtr, fmt *byte, a int32) int32 {
	return WrapPtr.PtrLog(wp, fmt, a)
}

func CallWrapPtrValRecvNilCheck(wp WrapPtr, fmt *byte, a int32) int32 {
	return WrapPtr.Log(wp, fmt, a)
}
`

	mainPkg, _ := buildMultiPkgGoIR(t, []struct{ path, src string }{{depPath, depSrc}}, mainSrc, spec)
	if err := mainPkg.Verify(); err != nil {
		t.Fatalf("mainPkg.Verify: %v", err)
	}

	// 1. No $expr Go-ABI thunks may be synthesized for promoted C variadic calls.
	for i := range mainPkg.NumFuncs() {
		sym := mainPkg.FuncAt(i).Sym()
		if strings.HasSuffix(sym, "$expr") {
			t.Errorf("unexpected Go-ABI $expr thunk synthesized for promoted C variadic method: %s", sym)
		}
	}

	// 2. All native variadic declarations must exist with exact fixed param counts.
	wantDecls := []struct {
		sym    string
		nFixed int
	}{
		{"local_log", 2},
		{"local_ptr_log", 2},
		{"pair_printf", 2},
		{"pair_ptr_printf", 2},
		{"big_printf", 2},
		{"empty_printf", 2},
	}
	for _, wd := range wantDecls {
		d := mainPkg.Func(wd.sym)
		if !d.Valid() || !d.IsDecl() {
			t.Fatalf("missing bodyless native decl %s", wd.sym)
		}
		if !d.Sig().IsNativeFunc() || !d.Sig().IsVariadic() || d.Sig().NumParams() != wd.nFixed {
			t.Errorf("decl %s: native=%v variadic=%v nFixed=%d, want (true, true, %d)",
				wd.sym, d.Sig().IsNativeFunc(), d.Sig().IsVariadic(), d.Sig().NumParams(), wd.nFixed)
		}
	}

	// 3. Verify zero OpSliceMake ([]any packing) and exact OpForeignCall AuxInt across all callers.
	checkCaller := func(fnSym string, wantCalls map[string]int, wantAuxInt int64) {
		t.Helper()
		fn := mainPkg.Func(fnSym)
		if !fn.Valid() {
			t.Fatalf("missing func %s", fnSym)
		}
		got := make(map[string]int)
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpSliceMake {
					t.Errorf("%s unexpectedly emitted OpSliceMake (Go variadic []any packing):\n%s", fnSym, fn.String())
				}
				if v.Op() == goir.OpForeignCall {
					got[v.SymName()]++
					if v.AuxInt() != wantAuxInt {
						t.Errorf("%s OpForeignCall[%s].AuxInt = %d, want %d", fnSym, v.SymName(), v.AuxInt(), wantAuxInt)
					}
				}
			}
		}
		for sym, wantN := range wantCalls {
			if got[sym] != wantN {
				t.Errorf("%s OpForeignCall[%s] count = %d, want %d\n%s", fnSym, sym, got[sym], wantN, fn.String())
			}
		}
	}

	checkCaller("main.CallPromotedMethodVal", map[string]int{
		"local_log":     5,
		"local_ptr_log": 2,
	}, 3)
	checkCaller("main.CallPromotedMethodExpr", map[string]int{
		"local_log":     5,
		"local_ptr_log": 4,
	}, 3)
	checkCaller("main.CallTupleForward", map[string]int{
		"local_log": 1,
	}, 3)
	checkCaller("main.CallCrossPackageAndAggregates", map[string]int{
		"pair_printf":     2,
		"pair_ptr_printf": 1,
		"big_printf":      2,
		"empty_printf":    2,
	}, 3)

	// 4. Nil-check semantics on MethodExpr: WrapPtr.PtrLog must NOT nil-check final embedded *LocalBase,
	//    while WrapPtr.Log (value receiver) MUST emit OpNilCheck before dereferencing *LocalBase.
	countNilChecks := func(fnSym string) int {
		fn := mainPkg.Func(fnSym)
		n := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				if b.Value(vi).Op() == goir.OpNilCheck {
					n++
				}
			}
		}
		return n
	}
	if got := countNilChecks("main.CallWrapPtrNilCheck"); got != 0 {
		t.Errorf("WrapPtr.PtrLog expected 0 OpNilCheck (pointer receiver allows nil), got %d", got)
	}
	if got := countNilChecks("main.CallWrapPtrValRecvNilCheck"); got != 1 {
		t.Errorf("WrapPtr.Log expected 1 OpNilCheck (value receiver derefs *LocalBase), got %d", got)
	}
}
