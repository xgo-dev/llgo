package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

// TestWindowsFaultVEHOverlayRoutingAndLayout verifies build-tag selection of
// fault_windows.go vs fault_other.go across Windows/Unix/Wasm targets and
// checks exact Win64 ABI layouts for winExceptionRecord and winExceptionPointers.
func TestWindowsFaultVEHOverlayRoutingAndLayout(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		goos         string
		goarch       string
		freestanding bool
		wantWinFault bool
		wantOther    bool
		wantWinEH    bool
	}{
		{"windows", "amd64", false, true, false, true},
		{"windows", "amd64", true, true, false, true},
		{"windows", "arm64", false, false, true, false},
		{"windows", "386", false, false, true, false},
		{"darwin", "arm64", false, false, false, false},
		{"linux", "amd64", false, false, false, false},
		{"wasip1", "wasm", true, false, true, false},
	} {
		spec := resolveSpec(t, tc.goos, tc.goarch)
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:       spec,
			GoMinor:      27,
			Freestanding: tc.freestanding,
		})
		if err != nil {
			t.Fatalf("Resolve(%s/%s fs=%v): %v", tc.goos, tc.goarch, tc.freestanding, err)
		}
		var names []string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		if got := slices.Contains(names, "fault_windows.go"); got != tc.wantWinFault {
			t.Fatalf("%s/%s fs=%v: fault_windows.go present=%v, want %v", tc.goos, tc.goarch, tc.freestanding, got, tc.wantWinFault)
		}
		if got := slices.Contains(names, "fault_other.go"); got != tc.wantOther {
			t.Fatalf("%s/%s fs=%v: fault_other.go present=%v, want %v", tc.goos, tc.goarch, tc.freestanding, got, tc.wantOther)
		}
		if got := slices.Contains(names, "eh_bridge_windows.go"); got != tc.wantWinEH {
			t.Fatalf("%s/%s fs=%v: eh_bridge_windows.go present=%v, want %v", tc.goos, tc.goarch, tc.freestanding, got, tc.wantWinEH)
		}
	}

	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       resolveSpec(t, "windows", "amd64"),
		GoMinor:      27,
		Freestanding: false,
	})
	if err != nil {
		t.Fatalf("Resolve(windows/amd64): %v", err)
	}
	byName := make(map[string][]byte, len(ps.Sources))
	for _, sf := range ps.Sources {
		byName[sf.Name] = sf.Src
	}

	fset := token.NewFileSet()
	extractDecls := func(fileName string, wantTypes map[string]bool) []ast.Decl {
		src := byName[fileName]
		if len(src) == 0 {
			t.Fatalf("missing %s in windows/amd64 runtime overlay", fileName)
		}
		af, perr := parser.ParseFile(fset, fileName, src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", fileName, perr)
		}
		var out []ast.Decl
		for _, d := range af.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts, ok := sp.(*ast.TypeSpec)
				if ok && wantTypes[ts.Name.Name] {
					out = append(out, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
				}
			}
		}
		return out
	}

	var decls []ast.Decl
	decls = append(decls, extractDecls("eh_bridge_windows.go", map[string]bool{
		"winM128A":   true,
		"winContext": true,
	})...)
	decls = append(decls, extractDecls("fault_windows.go", map[string]bool{
		"winExceptionRecord":   true,
		"winExceptionPointers": true,
	})...)

	trimmed := &ast.File{
		Name:  ast.NewIdent("runtime"),
		Decls: decls,
	}
	sizes := gotypes.SizesFor("gc", "amd64")
	pkg, cerr := (&gotypes.Config{
		Sizes:    sizes,
		Importer: mapImporter{"unsafe": gotypes.Unsafe},
	}).Check("runtime", fset, []*ast.File{trimmed}, nil)
	if cerr != nil {
		t.Fatalf("typecheck windows/amd64 VEH structs: %v", cerr)
	}

	checkStruct := func(name string, wantSize int64, wantOffsets []int64) {
		t.Helper()
		obj := pkg.Scope().Lookup(name)
		if obj == nil {
			t.Fatalf("missing type %s", name)
		}
		st := obj.Type().Underlying().(*gotypes.Struct)
		if gotSz := sizes.Sizeof(st); gotSz != wantSize {
			t.Fatalf("sizeof(%s) = %d, want %d", name, gotSz, wantSize)
		}
		fields := make([]*gotypes.Var, st.NumFields())
		for i := range fields {
			fields[i] = st.Field(i)
		}
		gotOffs := sizes.Offsetsof(fields)
		if len(gotOffs) != len(wantOffsets) {
			t.Fatalf("%s field count = %d, want %d", name, len(gotOffs), len(wantOffsets))
		}
		for i, want := range wantOffsets {
			if gotOffs[i] != want {
				t.Fatalf("%s.%s offset = %d, want %d", name, fields[i].Name(), gotOffs[i], want)
			}
		}
	}

	// Win64 EXCEPTION_RECORD: 4+4+8+8+4(+4 pad)+15*8 = 152 bytes.
	checkStruct("winExceptionRecord", 152, []int64{0, 4, 8, 16, 24, 32})
	// Win64 EXCEPTION_POINTERS: 8+8 = 16 bytes.
	checkStruct("winExceptionPointers", 16, []int64{0, 8})
}

// TestWindowsFaultVEHCompilerInvariants verifies that the windows/amd64 full
// runtime compiles rtWinVEHHandler, rtFaultInstall, rtPanicFault, and
// ehRaiseFaultVal cleanly, with VEH entrypoints strictly non-suspending,
// allocation-free, and linking kernel32 AddVectoredExceptionHandler.
func TestWindowsFaultVEHCompilerInvariants(t *testing.T) {
	t.Parallel()
	spec := resolveSpec(t, "windows", "amd64")
	out := compileFullRuntimePipeline(t, spec, backend.OptO2)

	for _, sym := range []string{
		"runtime.rtWinVEHHandler",
		"runtime.rtFaultInstall",
		"runtime.rtWinInitExeBounds",
		"runtime.rtWinUnwindLeafToAligned",
		"runtime.rtFaultCurrentGPanicOnFault",
		"runtime.ehRaiseFaultVal",
		"runtime.rtPanicFault",
	} {
		fn := out.cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s in windows/amd64 runtime CGU", sym)
		}
		if ff := out.facts.Func(sym); ff.Reachable() && ff.MaySuspend() {
			t.Errorf("%s must have MaySuspend==false", sym)
		}
		if out.cgu.Func(sym+"$resume") != nil || out.cgu.Func(sym+"$sb$resume") != nil {
			t.Errorf("%s must not generate $resume/$sb$resume", sym)
		}
	}

	for _, noAllocSym := range []string{
		"runtime.rtWinVEHHandler",
		"runtime.rtFaultInstall",
		"runtime.rtWinInitExeBounds",
		"runtime.rtWinUnwindLeafToAligned",
		"runtime.rtFaultCurrentGPanicOnFault",
	} {
		fn := out.cgu.Func(noAllocSym)
		for _, callee := range collectLIRCalls(fn) {
			if strings.HasPrefix(callee, "runtime.gcAlloc") || callee == "runtime.rtAllocZeroed" {
				t.Errorf("%s must not allocate via %s", noAllocSym, callee)
			}
		}
	}

	installFn := out.cgu.Func("runtime.rtFaultInstall")
	if !slices.Contains(collectLIRCalls(installFn), "AddVectoredExceptionHandler") {
		t.Errorf("runtime.rtFaultInstall missing AddVectoredExceptionHandler call: %v", collectLIRCalls(installFn))
	}
}
