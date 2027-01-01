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
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

// TestABI32DwarfEHAndWin386ReturnFlagEH verifies:
//   - Issue #3692 / #3280 (linux/386): __llgo_eh_personality sets the i386 EH
//     selector in DWARF register 2 (edx, not reg 1 ecx) and llgoUnwindException
//     pads its _Unwind_Exception header to 32 bytes matching libgcc on 32-bit.
//   - Issue #3280 (windows/386): runtime overlay routes to eh_stub.go +
//     eh_stub_flag_on.go + eh_stub_sched.go, and full runtime IR lowers cleanly
//     to return-flag EH without invoke/landingpad/resume/personality.
func TestABI32DwarfEHAndWin386ReturnFlagEH(t *testing.T) {
	t.Parallel()

	t.Run("Linux386PersonalityReg2AndHeaderLayout", func(t *testing.T) {
		t.Parallel()
		spec386 := resolveSpec(t, "linux", "386")
		art386 := getSharedRuntimeIR(t, spec386, fullOpenWorldConfig(backend.OptO2), backend.OptO2)

		idx := strings.Index(art386.ir, `@"__llgo_eh_personality"(`)
		if idx < 0 {
			idx = strings.Index(art386.ir, `@__llgo_eh_personality(`)
		}
		if idx < 0 {
			t.Fatal("linux/386 runtime IR missing __llgo_eh_personality")
		}
		lineStart := strings.LastIndexByte(art386.ir[:idx], '\n') + 1
		end := strings.Index(art386.ir[lineStart:], "\n}\n")
		if end < 0 {
			t.Fatal("linux/386 runtime IR malformed __llgo_eh_personality")
		}
		body := art386.ir[lineStart : lineStart+end]
		if !strings.Contains(body, `_Unwind_SetGR(ptr %p4, i32 2, i32 0)`) &&
			!strings.Contains(body, `"_Unwind_SetGR"(ptr %p4, i32 2, i32 0)`) &&
			!strings.Contains(body, `, i32 2, i32 0)`) {
			t.Fatalf("linux/386 __llgo_eh_personality must pass DWARF reg 2 (edx) to _Unwind_SetGR:\n%s", body)
		}
		if strings.Contains(body, `, i32 1, i32 0)`) {
			t.Fatalf("linux/386 __llgo_eh_personality must not clobber DWARF reg 1 (ecx):\n%s", body)
		}

		// Verify llgoUnwindException header puts panicVal at offset 32 on 32-bit
		// (matching libgcc sizeof(struct _Unwind_Exception) == 32 on i386).
		ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec386, GoMinor: 27})
		if err != nil {
			t.Fatalf("Resolve(linux/386): %v", err)
		}
		var ehSrc []byte
		for _, sf := range ps.Sources {
			if sf.Name == "eh_dwarf.go" {
				ehSrc = sf.Src
				break
			}
		}
		if len(ehSrc) == 0 {
			t.Fatal("missing eh_dwarf.go on linux/386")
		}
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "eh_dwarf.go", ehSrc, 0)
		if err != nil {
			t.Fatalf("parse eh_dwarf.go: %v", err)
		}
		var decls []ast.Decl
		for _, d := range af.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				if ts, ok := sp.(*ast.TypeSpec); ok && ts.Name.Name == "llgoUnwindException" {
					decls = append(decls, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
				}
			}
		}
		stubFile, _ := parser.ParseFile(fset, "stubs.go", `package runtime
import "unsafe"
type efaceWord struct { typ, data unsafe.Pointer }
type ehPanicTrace struct{}
`, 0)
		decls = append(stubFile.Decls, decls...)
		sizes32 := gotypes.SizesFor("gc", "386")
		pkg, err := (&gotypes.Config{
			Sizes:    sizes32,
			Importer: mapImporter{"unsafe": gotypes.Unsafe},
		}).Check("runtime", fset, []*ast.File{{Name: ast.NewIdent("runtime"), Decls: decls}}, nil)
		if err != nil {
			t.Fatalf("typecheck llgoUnwindException on 386: %v", err)
		}
		st := pkg.Scope().Lookup("llgoUnwindException").Type().Underlying().(*gotypes.Struct)
		fields := make([]*gotypes.Var, st.NumFields())
		for i := range fields {
			fields[i] = st.Field(i)
		}
		offs := sizes32.Offsetsof(fields)
		want := map[string]int64{
			"exceptionClass":   0,
			"exceptionCleanup": 8,
			"private1":         12,
			"private2":         16,
			"panicVal":         32,
		}
		for i, f := range fields {
			if exp, ok := want[f.Name()]; ok && offs[i] != exp {
				t.Fatalf("386 llgoUnwindException.%s offset = %d, want %d", f.Name(), offs[i], exp)
			}
		}
	})

	t.Run("Windows386ReturnFlagEHRoutingAndIR", func(t *testing.T) {
		t.Parallel()
		specWin386 := resolveSpec(t, "windows", "386")
		ps, err := overlay.Resolve("runtime", overlay.Config{Target: specWin386, GoMinor: 27})
		if err != nil {
			t.Fatalf("Resolve(windows/386): %v", err)
		}
		var names []string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		for _, want := range []string{"eh_stub.go", "eh_stub_flag_on.go", "eh_stub_sched.go"} {
			if !slices.Contains(names, want) {
				t.Fatalf("windows/386 runtime overlay missing %s", want)
			}
		}
		for _, forbid := range []string{"eh_stub_flag_off.go", "eh_dwarf.go", "eh_windows_amd64.go"} {
			if slices.Contains(names, forbid) {
				t.Fatalf("windows/386 runtime overlay must not include %s", forbid)
			}
		}

		art := getSharedRuntimeIR(t, specWin386, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
		for _, fn := range art.pipe.cgu.Funcs {
			if fn == nil || fn.NumBlocks() == 0 {
				continue
			}
			for bi := range fn.NumBlocks() {
				b := fn.BlockAt(bi)
				if b.Kind() == lir.BlockInvoke {
					t.Fatalf("windows/386 runtime LIR %s must not contain BlockInvoke", fn.Spec.Sym)
				}
				for vi := range b.NumValues() {
					op := fn.Value(b.ValueID(vi)).Op
					if op == lir.OpLandingPad || op == lir.OpResume {
						t.Fatalf("windows/386 runtime LIR %s must not contain %v", fn.Spec.Sym, op)
					}
				}
			}
		}
		for _, forbid := range []string{"\n  invoke ", " = landingpad ", "\n  resume ", " personality "} {
			if strings.Contains(art.ir, forbid) {
				t.Fatalf("windows/386 runtime IR must not contain %q", forbid)
			}
		}
		for _, want := range []string{`@"runtime.ehUnwindPtr"`, `@"runtime.ehCallDepth"`, `@"runtime.ehCheckUncaught"`} {
			if !strings.Contains(art.ir, want) {
				t.Fatalf("windows/386 runtime IR missing %s", want)
			}
		}
	})
}

// TestABI32ReflectCallReturnShapesAndWasmNativePtr verifies:
//   - Issue #3691: linux/386 reflectcall dispatches <=3-word returns via
//     { i32, i32, i32 } (and x87 float shapes) without hidden sret, while
//     linux/arm uses { i32, i32, i32, i32 }.
//   - Issue #3189: wasip1/wasm compiles rtWasmIsNativePtr cleanly into the
//     Wasm reflect ABI helpers.
func TestABI32ReflectCallReturnShapesAndWasmNativePtr(t *testing.T) {
	t.Parallel()

	t.Run("Linux386ReflectCall3RegReturn", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "linux", "386")
		art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
		if !strings.Contains(art.ir, "{ i32, i32, i32 }") {
			t.Fatal("linux/386 runtime IR missing 3-word register return { i32, i32, i32 } for reflectcall")
		}
		if !strings.Contains(art.ir, "{ i32, i32, i32, double }") {
			t.Fatal("linux/386 runtime IR missing 3i+1f register return { i32, i32, i32, double } for reflectcall")
		}
	})

	t.Run("LinuxARMReflectCall4RegReturn", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "linux", "arm")
		art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
		if !strings.Contains(art.ir, "{ i32, i32, i32, i32 }") {
			t.Fatal("linux/arm runtime IR missing 4-word register return { i32, i32, i32, i32 } for reflectcall")
		}
	})

	t.Run("Wasm32NativePtrReflectABI", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "wasip1", "wasm")
		art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
		if art.pipe.cgu.Func("runtime.rtWasmFlattenType") == nil ||
			art.pipe.cgu.Func("runtime.rtWasmPackFromGo") == nil ||
			art.pipe.cgu.Func("runtime.rtWasmUnpackToGo") == nil {
			t.Fatal("wasip1/wasm runtime CGU missing Wasm reflect ABI helpers")
		}
	})
}
