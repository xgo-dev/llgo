package llvm_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildLandingPad16PhiCGU(t *testing.T, personality, enterSym string, cleanupOnly bool) *lir.CGU {
	t.Helper()
	cgu := lir.NewCGU("eh_selector_test", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	lpPairT := cgu.AddStructType(16, 8, false, ptrT, i32T)

	// Two-invoke shared landingpad with 16 live pointer PHIs entering the
	// landingpad (Reproduces LLVM AArch64 -O0 RegAllocFast dropping a PHI
	// reload when live-in $x1 selector has no non-removable use).
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "llgo_test_defer16_phis",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i64T}},
		},
	})
	b0 := fn.AddBlock()
	bMid := fn.AddBlock()
	bDone := fn.AddBlock()
	bLPad := fn.AddBlock()

	slot := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
	which := fn.AddValue(b0, lir.OpParam, i64T, 1, "")
	const nPhi = 16
	aVals := make([]ssa.ValueID, nPhi)
	for i := range nPhi {
		idx := fn.AddValue(b0, lir.OpConstInt, i64T, int64(i), "")
		aVals[i] = fn.AddValue(b0, lir.OpCall, ptrT, 0, "ext_mk", idx)
		fn.Value(aVals[i]).AddFlags(lir.FlagNoUnwind)
	}
	c0 := fn.AddValue(b0, lir.OpConstInt, i64T, 0, "")
	inv0 := fn.AddValue(b0, lir.OpCall, voidT, 0, "ext_may_throw", which, c0)
	fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv0}, []ssa.BlockID{bMid, bLPad})

	bVals := make([]ssa.ValueID, nPhi)
	for i := range nPhi {
		idx := fn.AddValue(bMid, lir.OpConstInt, i64T, int64(i+100), "")
		bVals[i] = fn.AddValue(bMid, lir.OpCall, ptrT, 0, "ext_mk", idx)
		fn.Value(bVals[i]).AddFlags(lir.FlagNoUnwind)
	}
	c1 := fn.AddValue(bMid, lir.OpConstInt, i64T, 1, "")
	inv1 := fn.AddValue(bMid, lir.OpCall, voidT, 0, "ext_may_throw", which, c1)
	fn.SetBlock(bMid, lir.BlockInvoke, []ssa.ValueID{inv1}, []ssa.BlockID{bDone, bLPad})

	fn.SetBlock(bDone, lir.BlockRet, nil, nil)

	phis := make([]ssa.ValueID, nPhi)
	for i := range nPhi {
		phis[i] = fn.AddValue(bLPad, lir.OpPhi, ptrT, 0, "", aVals[i], bVals[i])
	}
	lp := fn.AddValue(bLPad, lir.OpLandingPad, ptrT, 0, personality)
	if cleanupOnly {
		fn.Value(lp).AddFlags(lir.FlagCleanup)
	}
	ent := fn.AddValue(bLPad, lir.OpCall, voidT, 0, enterSym, slot, lp)
	fn.Value(ent).AddFlags(lir.FlagNoUnwind)
	for i := range nPhi {
		idx := fn.AddValue(bLPad, lir.OpConstInt, i64T, int64(i), "")
		u := fn.AddValue(bLPad, lir.OpCall, voidT, 0, "ext_use", idx, phis[i])
		fn.Value(u).AddFlags(lir.FlagNoUnwind)
	}
	_ = fn.AddValue(bLPad, lir.OpResume, voidT, 0, "", lp)
	fn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

	// Explicit { ptr, i32 } cleanup landingpad form.
	fnClean := cgu.AddFunc(lir.FuncSpec{
		Sym: "llgo_test_cleanup_pair",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: i64T}},
		},
	})
	cc0 := fnClean.AddBlock()
	cOk := fnClean.AddBlock()
	cLPad := fnClean.AddBlock()
	cWhich := fnClean.AddValue(cc0, lir.OpParam, i64T, 0, "")
	cZero := fnClean.AddValue(cc0, lir.OpConstInt, i64T, 0, "")
	cinv := fnClean.AddValue(cc0, lir.OpCall, voidT, 0, "ext_may_throw", cWhich, cZero)
	fnClean.SetBlock(cc0, lir.BlockInvoke, []ssa.ValueID{cinv}, []ssa.BlockID{cOk, cLPad})
	fnClean.SetBlock(cOk, lir.BlockRet, nil, nil)
	clp := fnClean.AddValue(cLPad, lir.OpLandingPad, lpPairT, 0, personality)
	fnClean.Value(clp).AddFlags(lir.FlagCleanup)
	_ = fnClean.AddValue(cLPad, lir.OpResume, voidT, 0, "", clp)
	fnClean.SetBlock(cLPad, lir.BlockUnreachable, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	return cgu
}

// TestLandingPadSelectorPreserved verifies that emitLandingPad anchors field 1
// (the i32 EH selector in $x1) with a non-removable sideeffect inline asm sink
// at -O0 on AArch64 targets across both PhysPtr and { ptr, i32 } landingpads,
// omits the sink at -O1..-O3/-Os/-Oz and on non-AArch64 targets so empty
// cleanup pads fold with zero overhead, and compiles cleanly across opt levels.
func TestLandingPadSelectorPreserved(t *testing.T) {
	cgu := buildLandingPad16PhiCGU(t, "__llgo_eh_personality", "__llgo_eh_enter_lpad", false)

	// AArch64 targets at -O0 must emit 16 pointer PHIs plus non-removable
	// sideeffect selector sinks on both defer and cleanup landingpads.
	for _, spec := range []*target.Spec{
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "arm64"},
		{GOOS: "windows", GOARCH: "arm64"},
	} {
		irO0, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0})
		if err != nil {
			t.Fatalf("EmitIR(%s/%s -O0): %v", spec.GOOS, spec.GOARCH, err)
		}
		if got := strings.Count(irO0, " = phi ptr "); got != 16 {
			t.Fatalf("%s/%s -O0: expected 16 pointer PHIs at landingpad entry, got %d:\n%s",
				spec.GOOS, spec.GOARCH, got, irO0)
		}
		if got := strings.Count(irO0, " = extractvalue { ptr, i32 } "); got != 3 {
			t.Fatalf("%s/%s -O0: expected 3 extractvalue instructions (field 0 + field 1 on defer pad, field 1 on cleanup pad), got %d:\n%s",
				spec.GOOS, spec.GOARCH, got, irO0)
		}
		if got := strings.Count(irO0, `call void asm sideeffect "", "r"(i32 `); got != 2 {
			t.Fatalf("%s/%s -O0: expected 2 sideeffect selector sinks, got %d:\n%s",
				spec.GOOS, spec.GOARCH, got, irO0)
		}
		if got := strings.Count(irO0, ") nounwind willreturn\n"); got != 2 {
			t.Fatalf("%s/%s -O0: expected 2 nounwind willreturn selector sinks, got %d:\n%s",
				spec.GOOS, spec.GOARCH, got, irO0)
		}

		// Optimized levels on AArch64 must omit the sideeffect sink completely.
		for _, opt := range []backend.OptLevel{backend.OptO1, backend.OptO2, backend.OptO3, backend.OptOs, backend.OptOz} {
			irOpt, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: opt})
			if err != nil {
				t.Fatalf("EmitIR(%s/%s opt=%d): %v", spec.GOOS, spec.GOARCH, opt, err)
			}
			if strings.Contains(irOpt, "asm sideeffect") || strings.Contains(irOpt, "lpad.sel") {
				t.Fatalf("%s/%s opt=%d: unexpected selector sink in optimized IR:\n%s",
					spec.GOOS, spec.GOARCH, opt, irOpt)
			}
		}
	}

	// Non-AArch64, Wasm, and bare-metal targets must omit the AArch64 RegAllocFast selector sink.
	for _, spec := range []*target.Spec{
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "windows", GOARCH: "amd64"},
		{GOOS: "wasip1", GOARCH: "wasm"},
		{GOOS: "none", GOARCH: "arm64", Triple: "aarch64-none-elf"},
	} {
		for _, opt := range []backend.OptLevel{backend.OptO0, backend.OptO2} {
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: opt})
			if err != nil {
				t.Fatalf("EmitIR(%s/%s opt=%d): %v", spec.GOOS, spec.GOARCH, opt, err)
			}
			if strings.Contains(ir, "asm sideeffect") || strings.Contains(ir, "lpad.sel") ||
				(spec.GOARCH == "wasm" && strings.Contains(ir, " asm ")) {
				t.Fatalf("%s/%s opt=%d: unexpected AArch64 selector sink:\n%s",
					spec.GOOS, spec.GOARCH, opt, ir)
			}
		}
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available")
	}

	// Cross-compile the 16-PHI shared landingpad to AArch64 assembly on every
	// host (including amd64 CI) at -O0 and verify:
	//  1. The InlineAsm selector barrier is emitted in the landingpad.
	//  2. All 16 ext_use calls in the landingpad reload distinct PHI values
	//     from stack slots without dropping a reload via dead $x1 clobber.
	//  3. At -O2, the empty cleanup pad folds cleanly without _Unwind_Resume.
	for _, spec := range []*target.Spec{
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "arm64"},
	} {
		irO0, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0})
		if err != nil {
			t.Fatalf("EmitIR(%s/%s -O0): %v", spec.GOOS, spec.GOARCH, err)
		}
		asmO0, stderrO0, err := be.CompileIRToAsm(context.Background(), irO0, backend.Options{
			Target:   spec,
			OptLevel: backend.OptO0,
		})
		if err != nil {
			t.Fatalf("CompileIRToAsm(%s/%s -O0): %v\nstderr:\n%s", spec.GOOS, spec.GOARCH, err, stderrO0)
		}
		if got := strings.Count(asmO0, "InlineAsm Start") + strings.Count(asmO0, "//APP"); got < 2 {
			t.Fatalf("%s/%s -O0: expected >=2 landingpad selector InlineAsm barriers in AArch64 asm, got %d:\n%s",
				spec.GOOS, spec.GOARCH, got, asmO0)
		}
		reloads, spillsX1 := inspectLandingPadEntryAsm(asmO0)
		if reloads < 16 || spillsX1 != 0 {
			t.Fatalf("%s/%s -O0: expected >=16 PHI reloads and 0 x1 spills at landingpad entry (RegAllocFast dropped reload), got reloads=%d spillsX1=%d:\n%s",
				spec.GOOS, spec.GOARCH, reloads, spillsX1, asmO0)
		}

		irO2, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
		if err != nil {
			t.Fatalf("EmitIR(%s/%s -O2): %v", spec.GOOS, spec.GOARCH, err)
		}
		asmO2, stderrO2, err := be.CompileIRToAsm(context.Background(), irO2, backend.Options{
			Target:   spec,
			OptLevel: backend.OptO2,
		})
		if err != nil {
			t.Fatalf("CompileIRToAsm(%s/%s -O2): %v\nstderr:\n%s", spec.GOOS, spec.GOARCH, err, stderrO2)
		}
		if strings.Contains(asmO2, "InlineAsm Start") || strings.Contains(asmO2, "//APP") {
			t.Fatalf("%s/%s -O2: unexpected InlineAsm barrier in optimized AArch64 asm:\n%s",
				spec.GOOS, spec.GOARCH, asmO2)
		}
		if cleanFnAsm := extractAsmFunc(asmO2, "llgo_test_cleanup_pair"); strings.Contains(cleanFnAsm, "_Unwind_Resume") {
			t.Fatalf("%s/%s -O2: empty cleanup pad failed to fold away _Unwind_Resume:\n%s",
				spec.GOOS, spec.GOARCH, cleanFnAsm)
		}
	}

	host := hostTargetSpec()
	for _, opt := range []backend.OptLevel{backend.OptO0, backend.OptO1, backend.OptO2, backend.OptO3} {
		hostIR, err := llvm.EmitIR(cgu, backend.Options{Target: host, OptLevel: opt})
		if err != nil {
			t.Fatalf("EmitIR(host opt=%d): %v", opt, err)
		}
		out, err := be.CompileIR(hostIR, backend.Options{
			Target:     host,
			OptLevel:   opt,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("CompileIR(%s): %v\nIR:\n%s", fmt.Sprint(opt), err, hostIR)
		}
		if len(out.Object) == 0 {
			t.Fatalf("CompileIR(%s): empty object output", fmt.Sprint(opt))
		}
	}
}

// inspectLandingPadEntryAsm inspects the AArch64 landingpad entry block (%b3)
// of llgo_test_defer16_phis before the first call (__llgo_eh_enter_lpad),
// counting PHI `ldr` reloads and any `str x1,` spills. Without the sideeffect
// selector sink, LLVM -O0 RegAllocFast drops one PHI reload (15 instead of 16)
// and spills live-in selector register x1 into a PHI slot.
func inspectLandingPadEntryAsm(asm string) (reloads, spillsX1 int) {
	fnAsm := extractAsmFunc(asm, "llgo_test_defer16_phis")
	lines := strings.Split(fnAsm, "\n")
	inLPad := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.Contains(t, "%b3") {
			inLPad = true
			continue
		}
		if !inLPad {
			continue
		}
		if strings.HasPrefix(t, "bl") && strings.Contains(t, "eh_enter_lpad") {
			break
		}
		if strings.HasPrefix(t, "ldr\t") || strings.HasPrefix(t, "ldr ") {
			reloads++
		}
		if (strings.HasPrefix(t, "str\t") || strings.HasPrefix(t, "str ")) && strings.Contains(t, "x1,") {
			spillsX1++
		}
	}
	return reloads, spillsX1
}

func extractAsmFunc(asm, name string) string {
	lines := strings.Split(asm, "\n")
	start := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, name+":") || strings.HasPrefix(trimmed, "_"+name+":") {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, ".cfi_endproc") || strings.HasPrefix(trimmed, ".Lfunc_end") {
			end = i + 1
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}

// TestLandingPadSelectorO0Execution16Phis compiles the 2-invoke 16-pointer-PHI
// shared-landingpad CGU at -O0 to a native object file, links it with a tiny
// C++ unwind harness, and executes both unwind edges to verify every single
// one of the 16 incoming pointer PHIs arrives non-null with its exact expected
// pointer value (directly reproducing and guarding the LLVM AArch64 -O0
// RegAllocFast bug across Clang 18-23).
func TestLandingPadSelectorO0Execution16Phis(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Itanium C++ __gxx_personality_v0 unwind harness requires Unix host")
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available")
	}
	cxx := findNativeCXX(t)
	if cxx == "" {
		t.Skip("native C++ compiler not available for unwind execution test")
	}

	host := hostTargetSpec()
	cgu := buildLandingPad16PhiCGU(t, "__gxx_personality_v0", "llgo_test_enter_lpad", true)
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: host, OptLevel: backend.OptO0})
	if err != nil {
		t.Fatalf("EmitIR(-O0): %v", err)
	}
	if got := strings.Count(ir, " = phi ptr "); got != 16 {
		t.Fatalf("expected 16 pointer PHIs at landingpad entry, got %d:\n%s", got, ir)
	}
	if host.GOARCH == "arm64" && !strings.Contains(ir, `call void asm sideeffect "", "r"(i32 `) {
		t.Fatalf("expected AArch64 -O0 sideeffect selector sink in IR:\n%s", ir)
	}

	compiled, err := be.CompileIR(ir, backend.Options{
		Target:     host,
		OptLevel:   backend.OptO0,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileIR(-O0): %v", err)
	}

	tmpDir := t.TempDir()
	objPath := filepath.Join(tmpDir, "lpad16.o")
	if err := os.WriteFile(objPath, compiled.Object, 0o600); err != nil {
		t.Fatal(err)
	}

	const driverCXX = `
static int g_slots[256];
static long long g_expected_base = 0;
static int g_lpad_entered = 0;
static int g_checked_mask = 0;
static int g_fail_code = 0;

extern "C" {
void llgo_test_defer16_phis(void *slot, long long which);

void *ext_mk(long long idx) {
    return &g_slots[idx];
}

void ext_may_throw(long long which, long long site) {
    if (which == site) {
        throw 42;
    }
}

void llgo_test_enter_lpad(void *slot, void *ex) {
    if (slot == 0 || ex == 0) {
        g_fail_code = 1;
        return;
    }
    g_lpad_entered++;
}

void ext_use(long long idx, void *ptr) {
    void *want = &g_slots[g_expected_base + idx];
    if (ptr != want) {
        if (g_fail_code == 0) {
            g_fail_code = 10 + (int)idx;
        }
        return;
    }
    g_checked_mask |= (1 << (int)idx);
}
}

int main() {
    int dummy_slot = 0;
    for (int edge = 0; edge < 2; edge++) {
        g_expected_base = edge == 0 ? 0 : 100;
        g_lpad_entered = 0;
        g_checked_mask = 0;
        g_fail_code = 0;
        int caught = 0;
        try {
            llgo_test_defer16_phis(&dummy_slot, edge);
        } catch (int v) {
            if (v == 42) {
                caught = 1;
            }
        }
        if (!caught) return 100 + edge;
        if (g_fail_code != 0) return g_fail_code + edge * 30;
        if (g_lpad_entered != 1) return 110 + edge;
        if (g_checked_mask != 0xFFFF) return 120 + edge;
    }
    return 0;
}
`
	driverPath := filepath.Join(tmpDir, "driver.cc")
	if err := os.WriteFile(driverPath, []byte(driverCXX), 0o600); err != nil {
		t.Fatal(err)
	}
	exePath := filepath.Join(tmpDir, "lpad16_test")
	cmd := exec.Command(cxx, "-O0", driverPath, objPath, "-o", exePath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("link 16-PHI execution harness (%s): %v\n%s", cxx, err, string(out))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runCmd := exec.CommandContext(ctx, exePath)
	if out, err := runCmd.CombinedOutput(); err != nil {
		t.Fatalf("16-PHI -O0 landingpad execution failed (corrupted PHI on unwind): %v\n%s", err, string(out))
	}
}

func findNativeCXX(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat("/usr/bin/clang++"); err == nil {
			return "/usr/bin/clang++"
		}
	}
	for _, name := range []string{"clang++", "c++", "g++"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}
