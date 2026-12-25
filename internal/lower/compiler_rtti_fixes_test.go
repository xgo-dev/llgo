package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerSliceOfArraysGEPStride(t *testing.T) {
	src := `package slicearr

func IndexSliceOfArr(s [][2]uint16, i int) uint16 {
	return s[i][1]
}

func IndexArr(a [2]uint16, i int) uint16 {
	return a[i]
}

func IndexPtrArr(p *[2]uint16, i int) uint16 {
	return p[i]
}

func Index2DArr(a [3][2]uint16, i, j int) uint16 {
	return a[i][j]
}

func LitSliceOfArr() [][2]uint16 {
	return [][2]uint16{{1, 2}, {3, 4}, {5, 6}}
}

func IndexZeroSized(s []struct{}, i int) struct{} {
	return s[i]
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := buildMapPkg(t, spec, "example.com/slicearr", src)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit: %v", err)
	}

	collectGEPStrides := func(sym string) []int64 {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing function %q", sym)
		}
		var out []int64
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpGEP {
					out = append(out, v.AuxInt)
				}
			}
		}
		return out
	}

	// s[i][1] on [][2]uint16: outer slice index stride MUST be sizeof([2]uint16) == 4,
	// inner array index stride MUST be sizeof(uint16) == 2.
	strides := collectGEPStrides("example.com/slicearr.IndexSliceOfArr")
	var has4, has2 bool
	for _, st := range strides {
		if st == 4 {
			has4 = true
		}
		if st == 2 {
			has2 = true
		}
	}
	if !has4 || !has2 {
		t.Fatalf("IndexSliceOfArr GEP strides = %v, want both 4 ([2]uint16) and 2 (uint16)", strides)
	}

	// a[i] and p[i] on [2]uint16 / *[2]uint16 MUST use stride 2.
	for _, sym := range []string{"example.com/slicearr.IndexArr", "example.com/slicearr.IndexPtrArr"} {
		st := collectGEPStrides(sym)
		if len(st) != 1 || st[0] != 2 {
			t.Fatalf("%s GEP strides = %v, want [2]", sym, st)
		}
	}

	// a[i][j] on [3][2]uint16 MUST use outer stride 4 and inner stride 2.
	st2d := collectGEPStrides("example.com/slicearr.Index2DArr")
	if len(st2d) != 2 || st2d[0] != 4 || st2d[1] != 2 {
		t.Fatalf("Index2DArr GEP strides = %v, want [4 2]", st2d)
	}

	// [][2]uint16{{1, 2}, {3, 4}, {5, 6}} constructs each inner [2]uint16 with
	// two stride-2 GEPs and stores each element into the slice with stride-4 GEP.
	stLit := collectGEPStrides("example.com/slicearr.LitSliceOfArr")
	var litStride2, litStride4 int
	for _, st := range stLit {
		switch st {
		case 2:
			litStride2++
		case 4:
			litStride4++
		default:
			t.Fatalf("LitSliceOfArr unexpected GEP stride = %d (all=%v)", st, stLit)
		}
	}
	if litStride2 != 6 || litStride4 != 3 {
		t.Fatalf("LitSliceOfArr GEP strides = %v (2:%d, 4:%d), want six stride-2 and three stride-4", stLit, litStride2, litStride4)
	}

	// Zero-sized []struct{} indexing must NOT emit a stride-1 GEP.
	if stZ := collectGEPStrides("example.com/slicearr.IndexZeroSized"); len(stZ) != 0 {
		t.Fatalf("IndexZeroSized emitted unexpected GEPs %v", stZ)
	}

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
	if !strings.Contains(ir, "getelementptr inbounds i32, ptr") && !strings.Contains(ir, "getelementptr i32, ptr") {
		t.Fatalf("expected 4-byte stride GEP (i32) in LLVM IR for [][2]uint16")
	}
}

func TestLowerClearSliceScalarPointerAndZeroSized(t *testing.T) {
	src := `package clearsl

func ClearUint32(s []uint32) {
	clear(s)
}

func ClearStrings(s []string) {
	clear(s)
}

func ClearZero(s []struct{}) {
	clear(s)
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := buildMapPkg(t, spec, "example.com/clearsl", src)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit: %v", err)
	}

	countOp := func(fn *lir.Func, op lir.Op) int {
		n := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				if fn.Value(b.ValueID(vi)).Op == op {
					n++
				}
			}
		}
		return n
	}

	// 1. clear([]uint32): guarded OpMemset with 0 write barriers.
	fnU32 := cgu.Func("example.com/clearsl.ClearUint32")
	if fnU32 == nil {
		t.Fatal("missing ClearUint32")
	}
	if got := countOp(fnU32, lir.OpMemset); got != 1 {
		t.Fatalf("ClearUint32 OpMemset count = %d, want 1", got)
	}
	if got := countCallSym(fnU32, "runtime.gcWriteBarrierRange"); got != 0 {
		t.Fatalf("ClearUint32 unexpected gcWriteBarrierRange count = %d", got)
	}

	// 2. clear([]string): gcWriteBarrierRange BEFORE OpMemset inside the len > 0 block.
	fnStr := cgu.Func("example.com/clearsl.ClearStrings")
	if fnStr == nil {
		t.Fatal("missing ClearStrings")
	}
	if got := countOp(fnStr, lir.OpMemset); got != 1 {
		t.Fatalf("ClearStrings OpMemset count = %d, want 1", got)
	}
	if got := countCallSym(fnStr, "runtime.gcWriteBarrierRange"); got != 1 {
		t.Fatalf("ClearStrings gcWriteBarrierRange count = %d, want 1", got)
	}
	foundOrderedWB := false
	for bi := range fnStr.NumBlocks() {
		b := fnStr.Block(ssa.BlockID(bi))
		wbPos, memsetPos := -1, -1
		for vi := range b.NumValues() {
			v := fnStr.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && v.AuxSym == "runtime.gcWriteBarrierRange" {
				wbPos = vi
			}
			if v.Op == lir.OpMemset {
				memsetPos = vi
			}
		}
		if wbPos >= 0 && memsetPos > wbPos {
			foundOrderedWB = true
		}
	}
	if !foundOrderedWB {
		t.Fatal("ClearStrings must emit runtime.gcWriteBarrierRange strictly before OpMemset")
	}

	// 3. clear([]struct{}): zero-sized element is a clean no-op.
	fnZ := cgu.Func("example.com/clearsl.ClearZero")
	if fnZ == nil {
		t.Fatal("missing ClearZero")
	}
	if got := countOp(fnZ, lir.OpMemset); got != 0 {
		t.Fatalf("ClearZero OpMemset count = %d, want 0", got)
	}

	if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
}

func TestLowerPanicHelpersUnwindAndInvokeWithDefer(t *testing.T) {
	src := `package panicinv

type A interface {
	M() int
}
type AB interface {
	M() int
	N() int
}
type Box struct {
	V any
}

func WithDeferAll(s []int, p *int, x, y int, a any, ab AB, b1, b2 Box) (out int) {
	defer func() {
		if recover() != nil {
			out = -1
		}
	}()
	mk := make([]int, x)
	mk = append(mk, s...)
	mk = mk[:y]
	arr := [2]int(s)
	arrP := (*[2]int)(s)
	v := mk[y] + *p + arr[0] + arrP[0]
	v += x / y
	v += x << y
	_ = a.(int)
	var onlyA A = ab
	_ = onlyA.M()
	if a == any(b1) || b1 == b2 {
		v++
	}
	return v
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := buildMapPkg(t, spec, "example.com/panicinv", src)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit: %v", err)
	}

	fn := cgu.Func("example.com/panicinv.WithDeferAll")
	if fn == nil {
		t.Fatal("missing WithDeferAll")
	}

	mustInvoke := map[string]bool{
		"runtime.checkBounds":       false,
		"runtime.checkSliceBounds":  false,
		"runtime.panicSliceConvert": false,
		"runtime.checkNil":          false,
		"runtime.panicdivide":       false,
		"runtime.panicshift":        false,
		"runtime.makeslice":         false,
		"runtime.growsliceNoScan":   false,
		"runtime.panicAssert":       false,
		"runtime.nilinterequalVal":  false,
	}

	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op != lir.OpCall {
				continue
			}
			if _, tracked := mustInvoke[v.AuxSym]; tracked {
				if v.HasFlag(lir.FlagNoUnwind) {
					t.Fatalf("panic-capable runtime helper %q must NOT carry FlagNoUnwind", v.AuxSym)
				}
			}
		}
		if b.Kind() == lir.BlockInvoke && b.NumControls() == 1 {
			sym := fn.Value(b.Control(0)).AuxSym
			if _, tracked := mustInvoke[sym]; tracked {
				mustInvoke[sym] = true
			}
		}
	}

	for sym, seen := range mustInvoke {
		if !seen {
			t.Errorf("expected %q in defer-bearing WithDeferAll to lower as BlockInvoke", sym)
		}
	}

	if err := verifyLIRShadowFrameBalance(fn, map[string]bool{
		"runtime.makeslice":       true,
		"runtime.growsliceNoScan": true,
		"runtime.assertI2ITab":    true,
	}); err != nil {
		t.Fatalf("WithDeferAll shadow frame balance failed: %v", err)
	}
	if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
}

func TestLowerMapRangeCrossSuspendUsesHeapIter(t *testing.T) {
	src := `package mapcoro

func RangeSuspend(m map[int]int, ch <-chan int) int {
	sum := 0
	for k, v := range m {
		sum += k + v + <-ch
	}
	return sum
}

func RangeNoSuspend(m map[int]int) int {
	sum := 0
	for k, v := range m {
		sum += k + v
	}
	return sum
}
`
	for _, tc := range []struct {
		goos, goarch string
		wantFlagOff  int64
	}{
		{"linux", "amd64", 96},
		{"linux", "386", 64},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := buildMapPkg(t, spec, "example.com/mapcoro", src)
			facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/mapcoro"})

			work := pkg.Derive()
			if err := escape.Run(work, facts, escape.Options{}); err != nil {
				t.Fatalf("escape.Run: %v", err)
			}
			if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
				t.Fatalf("coro.LowerInto: %v", err)
			}
			if err := work.VerifyAndFreeze(); err != nil {
				t.Fatalf("VerifyAndFreeze: %v", err)
			}

			cgu, err := lower.Run(work, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			// Suspending RangeSuspend MUST heap-allocate maps.Iter via runtime.gcAlloc
			// (NEVER pass a stack OpStackAlloc into runtime.mapiterinit!).
			fnSusp := cgu.Func("example.com/mapcoro.RangeSuspend")
			if fnSusp == nil {
				t.Fatal("missing RangeSuspend")
			}
			inits := findCallsBySym(fnSusp, "runtime.mapiterinit")
			if len(inits) != 1 {
				t.Fatalf("RangeSuspend expected 1 runtime.mapiterinit, got %d", len(inits))
			}
			iterArg := fnSusp.Value(inits[0].ArgID(2))
			if iterArg.Op != lir.OpCall || iterArg.AuxSym != "runtime.gcAlloc" {
				t.Fatalf("RangeSuspend mapiterinit iter arg = (%v %q), want OpCall runtime.gcAlloc", iterArg.Op, iterArg.AuxSym)
			}
			// Verify started-flag offset in RangeSuspend$resume matches target maps.Iter size.
			fnRes := cgu.Func("example.com/mapcoro.RangeSuspend$resume")
			if fnRes == nil {
				t.Fatal("missing RangeSuspend$resume")
			}
			foundFlagOff := false
			for bi := range fnRes.NumBlocks() {
				b := fnRes.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := fnRes.Value(b.ValueID(vi))
					if v.Op == lir.OpFieldPtr && v.AuxSym == "iter.started" {
						if v.AuxInt != tc.wantFlagOff {
							t.Fatalf("iter.started offset = %d, want %d", v.AuxInt, tc.wantFlagOff)
						}
						foundFlagOff = true
					}
				}
			}
			if !foundFlagOff {
				t.Fatal("RangeSuspend$resume missing iter.started OpFieldPtr")
			}

			// Non-suspending RangeNoSuspend keeps maps.Iter on stack (zero runtime.gcAlloc).
			fnNoSusp := cgu.Func("example.com/mapcoro.RangeNoSuspend")
			if fnNoSusp == nil {
				t.Fatal("missing RangeNoSuspend")
			}
			if got := countCallSym(fnNoSusp, "runtime.gcAlloc"); got != 0 {
				t.Fatalf("RangeNoSuspend should keep maps.Iter on stack, got %d runtime.gcAlloc", got)
			}
			nsInits := findCallsBySym(fnNoSusp, "runtime.mapiterinit")
			if len(nsInits) != 1 || fnNoSusp.Value(nsInits[0].ArgID(2)).Op != lir.OpStackAlloc {
				t.Fatalf("RangeNoSuspend mapiterinit expected OpStackAlloc iter arg")
			}
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
		})
	}
}

func TestLowerUnsafeSliceAndStringChecks(t *testing.T) {
	src := `package unsafechk

import "unsafe"

func StrSigned(p *byte, n int) string        { return unsafe.String(p, n) }
func StrUnsigned(p *byte, n uint) string     { return unsafe.String(p, n) }
func SliceByte(p *byte, n int32) []byte      { return unsafe.Slice(p, n) }
func SliceI64(p *int64, n uint32) []int64    { return unsafe.Slice(p, n) }
func SliceI64Wide(p *int64, n int64) []int64 { return unsafe.Slice(p, n) }
func SliceZero(p *struct{}, n int) []struct{} { return unsafe.Slice(p, n) }
`
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"linux", "amd64"},
		{"linux", "386"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := buildMapPkg(t, spec, "example.com/unsafechk", src)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			for _, want := range []struct {
				fn       string
				panicLen string
				panicNil string
				wantUDiv bool
			}{
				{"example.com/unsafechk.StrSigned", "runtime.panicunsafestringlen", "runtime.panicunsafestringnilptr", false},
				{"example.com/unsafechk.StrUnsigned", "runtime.panicunsafestringlen", "runtime.panicunsafestringnilptr", false},
				{"example.com/unsafechk.SliceByte", "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr", false},
				{"example.com/unsafechk.SliceI64", "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr", true},
				{"example.com/unsafechk.SliceI64Wide", "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr", true},
				{"example.com/unsafechk.SliceZero", "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr", false},
			} {
				fn := cgu.Func(want.fn)
				if fn == nil {
					t.Fatalf("missing function %q", want.fn)
				}
				if len(findCallsBySym(fn, want.panicLen)) == 0 {
					t.Fatalf("%s missing call to %s", want.fn, want.panicLen)
				}
				if len(findCallsBySym(fn, want.panicNil)) == 0 {
					t.Fatalf("%s missing call to %s", want.fn, want.panicNil)
				}
				hasUDiv := false
				for bi := range fn.NumBlocks() {
					b := fn.Block(ssa.BlockID(bi))
					for vi := range b.NumValues() {
						if fn.Value(b.ValueID(vi)).Op == lir.OpUDiv {
							hasUDiv = true
						}
					}
				}
				if hasUDiv != want.wantUDiv {
					t.Fatalf("%s hasUDiv = %v, want %v", want.fn, hasUDiv, want.wantUDiv)
				}
			}

			if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
		})
	}
}
