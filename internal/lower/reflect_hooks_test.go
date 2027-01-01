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
			sigLay := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr}, []goir.TypeID{tPtr}, directive.CallConvGo, false)
			fb2 := pkg.NewFuncBuilder("reflect.funcLayout", sigLay)
			b2 := fb2.NewBlock()
			b2.Set(goir.Ret(fb2.Param(0)))
			pkg.AddFunc(fb2)

			pkg.Freeze()
			cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", tc.name, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.name, err)
			}

			hasCall := func(fnSym, calleeSym string) bool {
				fn := cgu.Func(fnSym)
				if fn == nil {
					t.Fatalf("missing lowered func %s", fnSym)
				}
				for vi := range fn.NumValues() {
					v := fn.Value(lir.ValueID(vi))
					if v.Op == lir.OpCall && v.AuxSym == calleeSym {
						return true
					}
				}
				return false
			}

			gotConv := hasCall("reflect.haveIdenticalUnderlyingType", "runtime.rtReflectFuncConvMismatch")
			gotLayout := hasCall("reflect.funcLayout", "runtime.rtRecordReflectFuncLayout")
			if gotConv != tc.wantHooks || gotLayout != tc.wantHooks {
				t.Fatalf("%s: convMismatchHook=%v layoutHook=%v, want %v", tc.name, gotConv, gotLayout, tc.wantHooks)
			}
		})
	}
}

// TestReflectFuncLayoutHookSkipsCoroSuspendRet verifies that emitReflectRetHook
// never injects runtime.rtRecordReflectFuncLayout on a coroutine suspend exit
// (OpCoroSuspend + OpUndef BlockRet), preventing undefined/coroFrame pointers
// from being passed as frametype when reflect.funcLayout suspends.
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

	ft := fb.Param(0)
	_ = fb.Param(1)
	doSusp := fb.Param(2)
	bEntry.Set(goir.If(doSusp, bSuspID, bRetID))
	bRet.Set(goir.Ret(ft))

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
	calls := 0
	for vi := range fn.NumValues() {
		v := fn.Value(lir.ValueID(vi))
		if v.Op == lir.OpCall && v.AuxSym == "runtime.rtRecordReflectFuncLayout" {
			calls++
		}
	}
	if calls != 1 {
		t.Fatalf("reflect.funcLayout emitted %d calls to rtRecordReflectFuncLayout, want 1 (normal return only, not suspend exit)", calls)
	}
}
