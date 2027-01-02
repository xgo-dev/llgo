package overlay_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

func extractIRFuncBody(t *testing.T, ir, sym string) string {
	t.Helper()
	quoted := `@"` + sym + `"(`
	plain := `@` + sym + `(`
	pos := 0
	for {
		idx := strings.Index(ir[pos:], "define ")
		if idx < 0 {
			t.Fatalf("runtime IR missing definition of %s", sym)
		}
		lineStart := pos + idx
		if lineStart > 0 && ir[lineStart-1] != '\n' {
			pos = lineStart + len("define ")
			continue
		}
		lineEnd := strings.IndexByte(ir[lineStart:], '\n')
		if lineEnd < 0 {
			t.Fatalf("runtime IR malformed definition header for %s", sym)
		}
		header := ir[lineStart : lineStart+lineEnd]
		if strings.Contains(header, quoted) || strings.Contains(header, plain) {
			end := strings.Index(ir[lineStart:], "\n}\n")
			if end < 0 {
				t.Fatalf("runtime IR malformed body for %s", sym)
			}
			return ir[lineStart : lineStart+end]
		}
		pos = lineStart + lineEnd + 1
	}
}

// TestABI32DwarfEHAndWin386ReturnFlagEH verifies:
//   - Issue #3692 / #3280 (linux/386): __llgo_eh_personality sets the i386 EH
//     selector in DWARF register 2 (edx, not reg 1 ecx) and llgoException
//     pads its _Unwind_Exception header to 32 bytes matching libgcc on 32-bit.
//   - Issue #3280 (windows/386): runtime overlay routes to eh_retflag_core.go +
//     eh_retflag_sched.go + eh_bridge_other.go, and full runtime IR lowers
//     cleanly to return-flag EH without invoke/landingpad/resume/personality.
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

		// Verify llgoException header puts panicVal at offset 32 on 32-bit
		// (matching libgcc sizeof(struct _Unwind_Exception) == 32 on i386).
		ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec386, GoMinor: 27})
		if err != nil {
			t.Fatalf("Resolve(linux/386): %v", err)
		}
		var coreSrc, unixSrc []byte
		for _, sf := range ps.Sources {
			switch sf.Name {
			case "eh_retflag_core.go":
				coreSrc = sf.Src
			case "eh_bridge_unix.go":
				unixSrc = sf.Src
			}
		}
		if len(coreSrc) == 0 || len(unixSrc) == 0 {
			t.Fatalf("missing eh_retflag_core.go (%dB) or eh_bridge_unix.go (%dB) on linux/386", len(coreSrc), len(unixSrc))
		}
		fset := token.NewFileSet()
		var decls []ast.Decl
		for _, pair := range []struct {
			name string
			src  []byte
		}{
			{"eh_retflag_core.go", coreSrc},
			{"eh_bridge_unix.go", unixSrc},
		} {
			af, err := parser.ParseFile(fset, pair.name, pair.src, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", pair.name, err)
			}
			for _, d := range af.Decls {
				gd, ok := d.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, sp := range gd.Specs {
					if ts, ok := sp.(*ast.TypeSpec); ok &&
						(ts.Name.Name == "llgoException" || ts.Name.Name == "ehPlatformHeader") {
						decls = append(decls, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
					}
				}
			}
		}
		stubFile, _ := parser.ParseFile(fset, "stubs.go", `package runtime
import "unsafe"
type efaceWord struct { typ, data unsafe.Pointer }
type ehPlatformTail struct{}
`, 0)
		decls = append(stubFile.Decls, decls...)
		sizes32 := gotypes.SizesFor("gc", "386")
		pkg, err := (&gotypes.Config{
			Sizes:    sizes32,
			Importer: mapImporter{"unsafe": gotypes.Unsafe},
		}).Check("runtime", fset, []*ast.File{{Name: ast.NewIdent("runtime"), Decls: decls}}, nil)
		if err != nil {
			t.Fatalf("typecheck llgoException on 386: %v", err)
		}
		hdrSt := pkg.Scope().Lookup("ehPlatformHeader").Type().Underlying().(*gotypes.Struct)
		hdrFields := make([]*gotypes.Var, hdrSt.NumFields())
		for i := range hdrFields {
			hdrFields[i] = hdrSt.Field(i)
		}
		hdrOffs := sizes32.Offsetsof(hdrFields)
		wantHdr := map[string]int64{
			"exceptionClass":   0,
			"exceptionCleanup": 8,
			"private1":         12,
			"private2":         16,
		}
		for i, f := range hdrFields {
			if exp, ok := wantHdr[f.Name()]; ok && hdrOffs[i] != exp {
				t.Fatalf("386 ehPlatformHeader.%s offset = %d, want %d", f.Name(), hdrOffs[i], exp)
			}
		}
		st := pkg.Scope().Lookup("llgoException").Type().Underlying().(*gotypes.Struct)
		fields := make([]*gotypes.Var, st.NumFields())
		for i := range fields {
			fields[i] = st.Field(i)
		}
		offs := sizes32.Offsetsof(fields)
		for i, f := range fields {
			if f.Name() == "panicVal" && offs[i] != 32 {
				t.Fatalf("386 llgoException.panicVal offset = %d, want 32", offs[i])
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
		for _, want := range []string{"eh_retflag_core.go", "eh_retflag_sched.go", "eh_bridge_other.go"} {
			if !slices.Contains(names, want) {
				t.Fatalf("windows/386 runtime overlay missing %s", want)
			}
		}
		for _, forbid := range []string{"eh_bridge_unix.go", "eh_bridge_windows.go", "eh_retflag_bare.go"} {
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
		for _, want := range []string{`@"runtime.gTLS"`, `@"runtime.ehCheckUncaught"`, `@"runtime.ehTakeUnwind"`} {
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
		// Verify rtReflectCallDispatchWide handles len(stkDyn)==0 ([16 x i32] inline
		// tail after splitting 4 leading words, i.e. 17..20-word calls like 10x float64)
		// for non-sret register returns on linux/386 instead of forcing sret.
		wideBody := extractIRFuncBody(t, art.ir, "runtime.rtReflectCallDispatchWide")
		for _, want := range []string{
			"{ i32, i32, i32 } (i32, i32, i32, i32, [16 x i32])",
			"{ i32, i32, i32, double } (i32, i32, i32, i32, [16 x i32])",
			"{ i32, i32, i32, double, double } (i32, i32, i32, i32, [16 x i32])",
		} {
			if !strings.Contains(wideBody, want) {
				t.Fatalf("linux/386 rtReflectCallDispatchWide missing case-0 inline-tail dispatch %q", want)
			}
		}
		// Verify rtReflectMakeFuncCall sets rawRets.ints[6] (offset 6*4 = 24) on
		// SysV 386 when plan.usesSRet is true so reflect.makeFuncStub returns via retl $4.
		mfBody := extractIRFuncBody(t, art.ir, "runtime.rtReflectMakeFuncCall")
		hasSlot6 := strings.Contains(mfBody, "mul i32 6, 4") ||
			strings.Contains(mfBody, "ptr %p1, i32 24")
		if !hasSlot6 || !strings.Contains(mfBody, "store i32 1, ptr ") || !strings.Contains(mfBody, "br i1 true, label %") {
			t.Fatalf("linux/386 rtReflectMakeFuncCall missing enabled rawRets.ints[6] (+24) SysV sret-pop flag store:\n%s", mfBody)
		}
	})

	t.Run("Windows386MakeFuncNoSysVSRetPop", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "windows", "386")
		art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
		mfBody := extractIRFuncBody(t, art.ir, "runtime.rtReflectMakeFuncCall")
		if strings.Contains(mfBody, "br i1 true, label %") || !strings.Contains(mfBody, "br i1 false, label %") {
			t.Fatalf("windows/386 rtReflectMakeFuncCall must constant-fold SysV retl $4 guard to false:\n%s", mfBody)
		}
	})

	t.Run("LinuxARMReflectCall4RegReturn", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "linux", "arm")
		art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
		if !strings.Contains(art.ir, "{ i32, i32, i32, i32 }") {
			t.Fatal("linux/arm runtime IR missing 4-word register return { i32, i32, i32, i32 } for reflectcall")
		}
		for _, forbid := range []string{"{ i32, i32, i32, i32, double }", "{ i32, i32, i32, i32, double, double }"} {
			if strings.Contains(art.ir, forbid) {
				t.Fatalf("linux/arm runtime IR must keep float returns on sret, found %s", forbid)
			}
		}

		// Verify rtChooseReflectRetShape on linux/arm routes >4 int words or
		// any float return (>0) to rtRetShapeSRet (i8 3) and never emits
		// rtRetShapeFloat1 (i8 6) / rtRetShapeFloat2 (i8 7) or >8 float check.
		chooseBody := extractIRFuncBody(t, art.ir, "runtime.rtChooseReflectRetShape")
		hasSGT := func(body, rhs string) bool {
			for _, line := range strings.Split(body, "\n") {
				if strings.Contains(line, "icmp sgt i32 ") && strings.HasSuffix(strings.TrimSpace(line), ", "+rhs) {
					return true
				}
			}
			return false
		}
		if !hasSGT(chooseBody, "4") || !hasSGT(chooseBody, "0") {
			t.Fatalf("linux/arm rtChooseReflectRetShape missing >4 int / >0 float checks:\n%s", chooseBody)
		}
		if hasSGT(chooseBody, "8") {
			t.Fatalf("linux/arm rtChooseReflectRetShape must not use >8 float threshold:\n%s", chooseBody)
		}
		for _, forbid := range []string{"ret i8 6", "ret i8 7"} {
			if strings.Contains(chooseBody, forbid) {
				t.Fatalf("linux/arm rtChooseReflectRetShape must not contain %q:\n%s", forbid, chooseBody)
			}
		}

		// Verify rtPlanCCGoReturn on linux/arm matches emitReflectMakeFuncARM32
		// (hiddenSRet for totalInts > 4 || totalFloats > 0, never > 8).
		planBody := extractIRFuncBody(t, art.ir, "runtime.rtPlanCCGoReturn")
		if hasSGT(planBody, "8") {
			t.Fatalf("linux/arm rtPlanCCGoReturn must not use >8 float threshold:\n%s", planBody)
		}
		if !hasSGT(planBody, "4") || !hasSGT(planBody, "0") {
			t.Fatalf("linux/arm rtPlanCCGoReturn missing >4 int / >0 float hiddenSRet checks:\n%s", planBody)
		}
		wideBody := extractIRFuncBody(t, art.ir, "runtime.rtReflectCallDispatchWide")
		if !strings.Contains(wideBody, "{ i32, i32, i32, i32 } (i32, i32, i32, i32, [16 x i32])") {
			t.Fatalf("linux/arm rtReflectCallDispatchWide missing case-0 inline-tail 4-reg dispatch")
		}
	})

	t.Run("LinuxARMInt64ReturnSequentialRegs", func(t *testing.T) {
		t.Parallel()
		clangPath, err := exec.LookPath("clang")
		if err != nil {
			t.Skipf("clang unavailable: %v", err)
		}
		// Lock down LLVM RetCC_ARM_AAPCS_Common ground truth: unlike CC_ARM_AAPCS
		// arguments, multi-value i64 returns pack sequentially into r0..r3 without
		// even-register alignment (so {i32, i64} -> r0, r1, r2 and {i32, i64, i32}
		// -> r0, r1, r2, r3 with no hidden sret).
		const probeIR = `
define { i32, i64 } @ret_i32_i64() {
  ret { i32, i64 } { i32 11, i64 8589934595 }
}
define { i32, i64, i32 } @ret_i32_i64_i32() {
  ret { i32, i64, i32 } { i32 11, i64 8589934595, i32 22 }
}
`
		cmd := exec.Command(clangPath, "--target=armv7-unknown-linux-gnueabihf", "-O2", "-x", "ir", "-", "-S", "-o", "-")
		cmd.Stdin = strings.NewReader(probeIR)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			errTxt := errBuf.String()
			if strings.Contains(errTxt, "unable to create target") || strings.Contains(errTxt, "unknown target") ||
				strings.Contains(errTxt, "No available targets") || strings.Contains(errTxt, "unsupported target") {
				t.Skipf("clang lacks armv7-unknown-linux-gnueabihf target: %s", strings.TrimSpace(errTxt))
			}
			t.Fatalf("clang armv7 probe failed: %v\n%s", err, errTxt)
		}
		asm := out.String()
		for _, want := range []string{
			"ret_i32_i64:",
			"ret_i32_i64_i32:",
			"mov\tr0, #11",
			"mov\tr1, #3",
			"mov\tr2, #2",
			"mov\tr3, #22",
		} {
			if !strings.Contains(asm, want) {
				t.Fatalf("LLVM armv7 RetCC probe missing %q:\n%s", want, asm)
			}
		}
		if strings.Contains(asm, "str\t") {
			t.Fatalf("LLVM armv7 {i32, i64, i32} unexpectedly spilled to hidden sret:\n%s", asm)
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
