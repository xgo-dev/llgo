package llvm

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/target"
)

func TestResolveTripleAddrSize2DefaultsToAVR(t *testing.T) {
	triple, err := resolveTriple(nil, 2)
	if err != nil {
		t.Fatalf("resolveTriple(nil, 2): %v", err)
	}
	if !strings.HasPrefix(strings.ToLower(triple), "avr") {
		t.Fatalf("resolveTriple(nil, 2) = %q, want avr*", triple)
	}
	rt, err := resolveTarget(nil, 2)
	if err != nil {
		t.Fatalf("resolveTarget(nil, 2): %v", err)
	}
	if rt.progAddrSpace != 1 || rt.addrIntType != "i16" {
		t.Fatalf("resolveTarget(nil, 2) = %+v, want progAddrSpace=1 addrIntType=i16", rt)
	}
}

func TestAVRExternalFuncValUsesProgAddrSpaceReloc(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := lir.NewCGU("avr_extfval", 2)
	ptrT := cgu.AddType(lir.PhysPtr, 2, 1)
	i16T := cgu.AddType(lir.PhysI16, 2, 1)
	goPtrMemT := cgu.AddStructType(4, 4, false, ptrT, i16T)
	// Imported Go function referenced ONLY via a $fval global (never directly called).
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:         "dep.Helper$fval",
		TypeID:      goPtrMemT,
		Linkage:     lir.LinkOnceODR,
		Vis:         lir.VisHidden,
		Const:       true,
		UnnamedAddr: true,
		Align:       4,
		Data:        make([]byte, 4),
		Relocs:      []lir.Reloc{{Offset: 0, Sym: "dep.Helper", Kind: lir.RelocAbsFuncPtr}},
	})
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: spec})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, `addrspacecast (ptr addrspace(1) @"dep.Helper" to ptr)`) {
		t.Fatalf("expected addrspace(1) program-memory reloc for imported funcval:\n%s", ir)
	}
	if !strings.Contains(ir, `declare void @"dep.Helper"(...)`) {
		t.Fatalf("expected external function declaration for dep.Helper:\n%s", ir)
	}
	if strings.Contains(ir, `@"dep.Helper" = external global`) {
		t.Fatalf("must not emit data-space external global for imported function:\n%s", ir)
	}
}

func TestAVRExternalNativeFuncPtrStaticInitUsesProgAddrSpaceReloc(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := lir.NewCGU("avr_extcdecl", 2)
	ptrT := cgu.AddType(lir.PhysPtr, 2, 1)
	// Static initializer `var cb CFunc = dep.ImportedCB` lowered via GlobalRelocFuncAddr -> RelocAbsFuncPtr.
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "main.cb",
		TypeID:  ptrT,
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
		Align:   1,
		Data:    make([]byte, 2),
		Relocs:  []lir.Reloc{{Offset: 0, Sym: "dep.ImportedCB", Kind: lir.RelocAbsFuncPtr}},
	})
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: spec})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, `addrspacecast (ptr addrspace(1) @"dep.ImportedCB" to ptr)`) {
		t.Fatalf("expected addrspace(1) program-memory reloc for imported native cdecl func ptr:\n%s", ir)
	}
	if !strings.Contains(ir, `declare void @"dep.ImportedCB"(...)`) {
		t.Fatalf("expected external function declaration for dep.ImportedCB:\n%s", ir)
	}
	if strings.Contains(ir, `@"dep.ImportedCB" = external global`) {
		t.Fatalf("must not emit data-space external global for imported native function:\n%s", ir)
	}
}

// TestDirectIfaceMultiRetPtrThunkCompilesO0AcrossTargets verifies that a
// promoted pointer thunk for a direct-interface aggregate returning multiple
// interfaces (such as `(os.dirEntry).Info() (FileInfo, error)`) compiles cleanly
// to object code at -O0 on Linux x86_64, Windows x86_64, and Wasm32 (no
// musttail backend failure).
func TestDirectIfaceMultiRetPtrThunkCompilesO0AcrossTargets(t *testing.T) {
	be, err := New(Config{})
	if err != nil {
		t.Skipf("native clang unavailable: %v", err)
	}
	defer be.Close()

	targets := []struct {
		name     string
		goos     string
		goarch   string
		wordSize int64
		addrSize int64
	}{
		{"linux_amd64", "linux", "amd64", 8, 8},
		{"windows_amd64", "windows", "amd64", 8, 8},
		{"wasip1_wasm", "wasip1", "wasm", 8, 4},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			pkg := goir.NewPackage("main", tc.wordSize, tc.addrSize)
			tByte := pkg.AddBasicType(goir.TypeUint8)
			tPtrByte := pkg.AddPointerType(tByte)
			tAny := pkg.AddInterfaceType("any", nil)
			tDirEntry := pkg.AddStructType("os.dirEntry", []goir.FieldDesc{
				{Name: "fs", TypeID: tPtrByte},
			})
			_ = pkg.AddPointerType(tDirEntry)

			infoSig := pkg.AddFuncType([]goir.TypeID{tDirEntry}, []goir.TypeID{tAny, tAny}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder("(os.dirEntry).Info", infoSig)
			b0 := fb.AddBlock()
			z0 := fb.AddConstNil(b0, tAny)
			z1 := fb.AddConstNil(b0, tAny)
			fb.SetBlock(b0, goir.Ret(z0, z1))
			pkg.AddFunc(fb)

			pkg.Freeze()
			cgu := lir.NewCGU("main", tc.addrSize)
			tm := typelayout.NewMapper(pkg, cgu, spec)
			if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
				Types:           tm,
				TypelinkVisible: func(string) bool { return true },
				GoVersion:       "go1.26",
			}); err != nil {
				t.Fatalf("reflectdata.Lower: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			out, err := be.CompileCGU(cgu, backend.Options{
				Target:     spec,
				OptLevel:   backend.OptO0,
				EmitObject: true,
			})
			if err != nil {
				if strings.Contains(err.Error(), "No available targets are compatible") ||
					strings.Contains(err.Error(), "unable to create target") {
					t.Skipf("local clang lacks %s backend: %v", tc.name, err)
				}
				t.Fatalf("CompileCGU(%s, -O0) failed: %v", tc.name, err)
			}
			if out == nil || len(out.Object) == 0 {
				t.Fatalf("CompileCGU(%s, -O0) produced empty object", tc.name)
			}
		})
	}
}
