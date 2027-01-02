package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestReflectHooksGatedByFreestanding verifies that internal/lower's GOROOT
// reflect hooks (runtime.rtReflectFuncConvMismatch and
// runtime.rtRecordReflectFuncLayout) are emitted on hosted targets and omitted
// on freestanding targets (both WebAssembly and bare-metal MCUs), matching the
// `//go:build llgo && !freestanding` runtime overlay.
func TestReflectHooksGatedByFreestanding(t *testing.T) {
	cases := []struct {
		name      string
		goos      string
		goarch    string
		board     string
		wordSize  int64
		addrSize  int64
		wantHooks bool
	}{
		{"hosted_linux_amd64", "linux", "amd64", "", 8, 8, true},
		{"wasm_wasip1", "wasip1", "wasm", "", 8, 4, false},
		{"baremetal_atmega328p", "", "", "atmega328p", 4, 2, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.board)
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := goir.NewPackage("reflect", tc.wordSize, tc.addrSize)
			tPtr := pkg.AddBasicType(goir.TypeUnsafePtr)
			tBool := pkg.AddBasicType(goir.TypeBool)

			// reflect.haveIdenticalUnderlyingType(t, v unsafe.Pointer) bool
			sigIdent := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr}, []goir.TypeID{tBool}, directive.CallConvGo, false)
			fb1 := pkg.NewFuncBuilder("reflect.haveIdenticalUnderlyingType", sigIdent)
			b1 := fb1.NewBlock()
			_, _ = fb1.Param(0), fb1.Param(1)
			b1.Set(goir.Ret(b1.AddConstInt(tBool, 1).ID()))
			pkg.AddFunc(fb1)

			// reflect.funcLayout(ft, rcvr unsafe.Pointer) unsafe.Pointer
			tUptr := pkg.AddBasicType(goir.TypeUintptr)
			sigLay := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr}, []goir.TypeID{tPtr}, directive.CallConvGo, false)
			fb2 := pkg.NewFuncBuilder("reflect.funcLayout", sigLay)
			b2 := fb2.NewBlock()
			_, _ = fb2.Param(0), fb2.Param(1)
			frameAddr := b2.AddConstInt(tUptr, 0x2000).ID()
			framePtr := b2.AddOp(goir.OpConvert, tPtr, ssa.NoValue, 0, 0, tPtr, frameAddr).ID()
			b2.Set(goir.Ret(framePtr))
			pkg.AddFunc(fb2)

			pkg.Freeze()
			cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", tc.name, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.name, err)
			}

			findCalls := func(fnSym, calleeSym string) []*lir.Value {
				fn := cgu.Func(fnSym)
				if fn == nil {
					t.Fatalf("missing lowered func %s", fnSym)
				}
				var out []*lir.Value
				for vi := range fn.NumValues() {
					v := fn.Value(lir.ValueID(vi))
					if v.Op == lir.OpCall && v.AuxSym == calleeSym {
						out = append(out, v)
					}
				}
				return out
			}

			convCalls := findCalls("reflect.haveIdenticalUnderlyingType", "runtime.rtReflectFuncConvMismatch")
			layoutCalls := findCalls("reflect.funcLayout", "runtime.rtRecordReflectFuncLayout")
			gotConv := len(convCalls) > 0
			gotLayout := len(layoutCalls) > 0
			if gotConv != tc.wantHooks || gotLayout != tc.wantHooks {
				t.Fatalf("%s: convMismatchHook=%v layoutHook=%v, want %v", tc.name, gotConv, gotLayout, tc.wantHooks)
			}
			if tc.wantHooks {
				verifyRecordReflectFuncLayoutCall(t, cgu.Func("reflect.funcLayout"), layoutCalls)
			}
		})
	}
}

func verifyRecordReflectFuncLayoutCall(t *testing.T, fn *lir.Func, calls []*lir.Value) {
	t.Helper()
	if len(calls) != 1 {
		t.Fatalf("reflect.funcLayout emitted %d calls to rtRecordReflectFuncLayout, want 1", len(calls))
	}
	call := calls[0]
	goArgCount := call.NumArgs()
	if cs, ok := fn.CallSig(call.ID); ok && len(cs.Params) > 0 && cs.Params[len(cs.Params)-1].IsSwiftSelf() {
		goArgCount--
	}
	if goArgCount != 3 {
		t.Fatalf("rtRecordReflectFuncLayout call has %d Go args (total %d), want 3 (frameType, ftParam, rcvrParam)", goArgCount, call.NumArgs())
	}
	frameArg := call.Arg(0)
	ftArg := call.Arg(1)
	rcvrArg := call.Arg(2)
	if ftArg.Op != lir.OpParam || ftArg.AuxInt != 0 {
		t.Fatalf("rtRecordReflectFuncLayout arg 1 = (%v, aux=%d), want OpParam 0 (ftParam)", ftArg.Op, ftArg.AuxInt)
	}
	if rcvrArg.Op != lir.OpParam || rcvrArg.AuxInt != 1 {
		t.Fatalf("rtRecordReflectFuncLayout arg 2 = (%v, aux=%d), want OpParam 1 (rcvrParam)", rcvrArg.Op, rcvrArg.AuxInt)
	}
	if frameArg.ID == ftArg.ID || frameArg.ID == rcvrArg.ID {
		t.Fatalf("rtRecordReflectFuncLayout arg 0 unexpectedly aliases param (id=%d)", frameArg.ID)
	}
	// Verify the returned value of the normal BlockRet matches arg 0 (frameType).
	matchedRet := false
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.Kind() == lir.BlockRet && b.NumControls() >= 1 && b.Control(0) == frameArg.ID {
			matchedRet = true
			break
		}
	}
	if !matchedRet {
		t.Fatalf("rtRecordReflectFuncLayout arg 0 (id=%d) does not match returned frameType", frameArg.ID)
	}
}

// TestReflectFuncLayoutHookSkipsCoroSuspendRet verifies that emitReflectRetHook
// never injects runtime.rtRecordReflectFuncLayout on a coroutine suspend exit
// (OpCoroSuspend + OpUndef BlockRet), preventing undefined/coroFrame pointers
// from being passed as frametype when reflect.funcLayout suspends, while
// passing all 3 arguments (frameType, ftParam, rcvrParam) on the normal return.
func TestReflectFuncLayoutHookSkipsCoroSuspendRet(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("reflect", 8, 8)
	tPtr := pkg.AddBasicType(goir.TypeUnsafePtr)
	tBool := pkg.AddBasicType(goir.TypeBool)
	tUptr := pkg.AddBasicType(goir.TypeUintptr)

	sigLay := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr, tBool}, []goir.TypeID{tPtr}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("reflect.funcLayout", sigLay)
	bEntryID := fb.AddBlock()
	bRetID := fb.AddBlock()
	bSuspID := fb.AddBlock()
	bEntry := fb.Block(bEntryID)
	bRet := fb.Block(bRetID)
	bSusp := fb.Block(bSuspID)

	_ = fb.Param(0)
	_ = fb.Param(1)
	doSusp := fb.Param(2)
	bEntry.Set(goir.If(doSusp, bSuspID, bRetID))
	retRaw := bRet.AddConstInt(tUptr, 0x2000).ID()
	retFrame := bRet.AddOp(goir.OpConvert, tPtr, ssa.NoValue, 0, 0, tPtr, retRaw).ID()
	bRet.Set(goir.Ret(retFrame))

	frameRaw := bSusp.AddConstInt(tUptr, 0x1000).ID()
	_, _ = bSusp.AddMemOp(goir.OpCoroSuspend, fb.InitMem(), 1, 0, 0, nil, frameRaw)
	undefRet := bSusp.AddOp(goir.OpUndef, tPtr, ssa.NoValue, 0, 0, 0).ID()
	bSusp.Set(goir.Ret(undefRet))
	pkg.AddFunc(fb)

	pkg.Freeze()
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("reflect.funcLayout")
	if fn == nil {
		t.Fatal("missing reflect.funcLayout")
	}
	var calls []*lir.Value
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		hasUndefRet := b.Kind() == lir.BlockRet && b.NumControls() > 0 && fn.Value(b.Control(0)).Op == lir.OpUndef
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.rtRecordReflectFuncLayout" {
				if hasUndefRet {
					t.Fatal("rtRecordReflectFuncLayout emitted on coroutine suspend exit block")
				}
				calls = append(calls, v)
			}
		}
	}
	verifyRecordReflectFuncLayoutCall(t, fn, calls)
}
