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

// TestLowerGoJSSPImportBridge verifies that a 32-bit js/wasm //go:wasmimport
// gojs declaration lowers into a LinkWeakODR Go ABI0 SP-frame bridge that
// saves/restores runtime.jsCurrentSP and invokes the raw single-i32 gojs import.
func TestLowerGoJSSPImportBridge(t *testing.T) {
	spec, err := target.Resolve("js", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(js/wasm): %v", err)
	}

	pkg := goir.NewPackage("syscall/js", 8, 4)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	strT := pkg.AddBasicType(goir.TypeString)
	boolT := pkg.AddBasicType(goir.TypeBool)

	// Mirrors //go:wasmimport gojs syscall/js.valueGet
	getSig := pkg.AddFuncType([]goir.TypeID{i64T, strT}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbGet := pkg.NewFuncBuilder("gojs.syscall/js.valueGet", getSig)
	fbGet.SetWasmImport("gojs", "syscall/js.valueGet")
	pkg.AddFunc(fbGet)

	// Mirrors //go:wasmimport gojs runtime.walltime (multi-return)
	wtSig := pkg.AddFuncType(nil, []goir.TypeID{i64T, i32T}, directive.CallConvGo, false)
	fbWT := pkg.NewFuncBuilder("gojs.runtime.walltime", wtSig)
	fbWT.SetWasmImport("gojs", "runtime.walltime")
	pkg.AddFunc(fbWT)

	// Mirrors //go:wasmimport gojs syscall/js.valueCall (multi-return with bool)
	callSig := pkg.AddFuncType([]goir.TypeID{i64T, strT}, []goir.TypeID{i64T, boolT}, directive.CallConvGo, false)
	fbCall := pkg.NewFuncBuilder("gojs.syscall/js.valueCall", callSig)
	fbCall.SetWasmImport("gojs", "syscall/js.valueCall")
	pkg.AddFunc(fbCall)

	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	for _, tc := range []struct {
		bridgeSym  string
		importName string
		wantRets   int
	}{
		{"gojs.syscall/js.valueGet", "syscall/js.valueGet", 1},
		{"gojs.runtime.walltime", "runtime.walltime", 2},
		{"gojs.syscall/js.valueCall", "syscall/js.valueCall", 2},
	} {
		bridge := cgu.Func(tc.bridgeSym)
		if bridge == nil || bridge.NumBlocks() == 0 {
			t.Fatalf("missing synthesized GoJS bridge body for %q", tc.bridgeSym)
		}
		if bridge.Spec.Linkage != lir.LinkWeakODR {
			t.Fatalf("%q linkage = %v, want LinkWeakODR", tc.bridgeSym, bridge.Spec.Linkage)
		}
		if bridge.Spec.Platform.WasmImportMod != "" {
			t.Fatalf("bridge %q should not carry WasmImportMod directly (got %q)",
				tc.bridgeSym, bridge.Spec.Platform.WasmImportMod)
		}
		if len(bridge.Spec.Sig.Results) != tc.wantRets {
			t.Fatalf("%q results = %d, want %d", tc.bridgeSym, len(bridge.Spec.Sig.Results), tc.wantRets)
		}

		rawSym := "__llgo_gojs_raw." + tc.importName
		raw := cgu.Func(rawSym)
		if raw == nil {
			t.Fatalf("missing raw gojs import decl %q", rawSym)
		}
		if raw.Spec.Platform.WasmImportMod != "gojs" || raw.Spec.Platform.WasmImportName != tc.importName {
			t.Fatalf("%q import = (%q, %q), want (gojs, %q)",
				rawSym, raw.Spec.Platform.WasmImportMod, raw.Spec.Platform.WasmImportName, tc.importName)
		}
		if len(raw.Spec.Sig.Params) != 1 || len(raw.Spec.Sig.Results) != 0 {
			t.Fatalf("%q raw sig = (%d params, %d rets), want (1 i32 param, 0 rets)",
				rawSym, len(raw.Spec.Sig.Params), len(raw.Spec.Sig.Results))
		}

		var sawRawCall, sawSPSym, sawStackAlloc bool
		for bi := range bridge.NumBlocks() {
			b := bridge.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := bridge.Value(b.ValueID(vi))
				switch v.Op {
				case lir.OpCall:
					if v.AuxSym == rawSym {
						sawRawCall = true
					}
				case lir.OpSymAddr:
					if v.AuxSym == "runtime.jsCurrentSP" {
						sawSPSym = true
					}
				case lir.OpStackAlloc:
					sawStackAlloc = true
				}
			}
		}
		if !sawRawCall || !sawSPSym || !sawStackAlloc {
			t.Fatalf("%q bridge missing expected ops: rawCall=%v spSym=%v stackAlloc=%v",
				tc.bridgeSym, sawRawCall, sawSPSym, sawStackAlloc)
		}
	}
}

// TestLowerWasmAddressOnlyFuncDeclPreservesExactSig verifies that an address-only
// cross-package function value (OpFuncAddr without a direct OpCall, such as
// ignoringEINTRIO(syscall.Write, ...) in internal/poll on js/wasm) receives an
// external LIR declaration with its exact Go function signature rather than
// an empty void() prototype, preventing wasm-ld signature_mismatch traps at -O2.
func TestLowerWasmAddressOnlyFuncDeclPreservesExactSig(t *testing.T) {
	spec, err := target.Resolve("js", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(js/wasm): %v", err)
	}

	pkg := goir.NewPackage("example.com/pollrepro", 8, 4)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	slT := pkg.AddSliceType(u8T)
	writeSigT := pkg.AddFuncType([]goir.TypeID{i64T, slT}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	getterSigT := pkg.AddFuncType(nil, []goir.TypeID{writeSigT}, directive.CallConvGo, false)
	writeSym := pkg.AddSymbol("syscall.Write")

	fb := pkg.NewFuncBuilder("example.com/pollrepro.GetWrite", getterSigT)
	b0 := fb.NewBlock()
	fnAddr := b0.AddOp(goir.OpFuncAddr, writeSigT, ssa.NoValue, 0, writeSym, 0)
	b0.Set(goir.Ret(fnAddr.ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	decl := cgu.Func("syscall.Write")
	if decl == nil {
		t.Fatalf("missing external func decl for address-only syscall.Write")
	}
	if len(decl.Spec.Sig.Params) != 2 || len(decl.Spec.Sig.Results) != 1 {
		t.Fatalf("syscall.Write decl sig = (%d params, %d results), want (2 params, 1 result)",
			len(decl.Spec.Sig.Params), len(decl.Spec.Sig.Results))
	}
}
