package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
)

// TestReflectHooksGatedByFreestanding verifies that internal/lower's GOROOT
// reflect entry hook (runtime.rtReflectFuncConvMismatch in
// reflect.haveIdenticalUnderlyingType) is emitted on hosted targets and omitted
// on freestanding targets (both WebAssembly and bare-metal MCUs), matching the
// `//go:build llgo && !freestanding` runtime overlay.
//
// Note: reflect.funcLayout's runtime.rtRecordReflectFuncLayout return hook is
// injected pre-coroutine in Stage 4 (internal/opt/reflect_hooks.go) and tested
// end-to-end across dual-body, single-body, and freestanding/Wasm targets in
// internal/opt/reflect_hooks_test.go.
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

			pkg.Freeze()
			cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", tc.name, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.name, err)
			}

			fn := cgu.Func("reflect.haveIdenticalUnderlyingType")
			if fn == nil {
				t.Fatal("missing lowered func reflect.haveIdenticalUnderlyingType")
			}
			gotConv := false
			for vi := range fn.NumValues() {
				v := fn.Value(lir.ValueID(vi))
				if v.Op == lir.OpCall && v.AuxSym == "runtime.rtReflectFuncConvMismatch" {
					gotConv = true
					break
				}
			}
			if gotConv != tc.wantHooks {
				t.Fatalf("%s: convMismatchHook=%v, want %v", tc.name, gotConv, tc.wantHooks)
			}
		})
	}
}
