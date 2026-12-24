package llvm

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// SetProbeWellKnownWindowsClangForTest overrides well-known Windows clang
// probing for the duration of t so no-clang tests do not rely on PATH hacks.
func SetProbeWellKnownWindowsClangForTest(t *testing.T, enabled bool) {
	t.Helper()
	prev := probeWellKnownWindowsClang
	probeWellKnownWindowsClang = enabled
	t.Cleanup(func() { probeWellKnownWindowsClang = prev })
}

func TestWellKnownWindowsClangPaths(t *testing.T) {
	env := map[string]string{
		"ProgramFiles":      `C:\Program Files`,
		"ProgramFiles(x86)": `C:\Program Files (x86)`,
		"USERPROFILE":       `C:\Users\ci`,
		"ProgramData":       `C:\ProgramData`,
		"MSYS2_ROOT":        `E:\msys64`,
	}
	got := wellKnownWindowsClangPaths(func(k string) string { return env[k] })
	for _, want := range []string{
		`C:\Program Files\LLVM\bin\clang.exe`,
		`C:\Program Files (x86)\LLVM\bin\clang.exe`,
		`C:\Users\ci\scoop\apps\llvm\current\bin\clang.exe`,
		`C:\Users\ci\scoop\shims\clang.exe`,
		`C:\ProgramData\chocolatey\bin\clang.exe`,
		`E:\msys64\clang64\bin\clang.exe`,
		`E:\msys64\clangarm64\bin\clang.exe`,
	} {
		if !slices.Contains(got, want) {
			t.Errorf("wellKnownWindowsClangPaths missing %q; got %v", want, got)
		}
	}

	// Empty env must not probe unauthenticated C:\msys64 paths.
	def := wellKnownWindowsClangPaths(func(string) string { return "" })
	if len(def) == 0 || def[0] != `C:\Program Files\LLVM\bin\clang.exe` {
		t.Fatalf("default first Windows clang path = %v", def)
	}
	for _, forbidden := range []string{`C:\msys64\clang64\bin\clang.exe`, `C:\msys64\clangarm64\bin\clang.exe`} {
		if slices.Contains(def, forbidden) {
			t.Fatalf("wellKnownWindowsClangPaths must not include unauthenticated %q without MSYS2_ROOT", forbidden)
		}
	}
	seen := make(map[string]bool, len(def))
	for _, p := range def {
		if seen[p] {
			t.Fatalf("duplicate candidate %q in %v", p, def)
		}
		seen[p] = true
	}
}

func TestWindowsDefaultPersonalityIsItaniumCompatible(t *testing.T) {
	cases := []struct {
		spec     *target.Spec
		addrSize int64
	}{
		{&target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}, 8},
		{&target.Spec{GOOS: "windows", GOARCH: "arm64", Triple: "aarch64-pc-windows-msvc"}, 8},
		{&target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}, 4},
		{&target.Spec{GOOS: "linux", GOARCH: "amd64"}, 8},
		{&target.Spec{GOOS: "darwin", GOARCH: "arm64"}, 8},
	}
	for _, tc := range cases {
		rt, err := resolveTarget(tc.spec, tc.addrSize)
		if err != nil {
			t.Fatalf("resolveTarget(%+v): %v", tc.spec, err)
		}
		if rt.defaultPersonality == "__C_specific_handler" {
			t.Fatalf("resolveTarget(%+v) chose WinEH personality __C_specific_handler which is incompatible with Itanium landingpad IR", tc.spec)
		}
		if rt.defaultPersonality != "__gxx_personality_v0" {
			t.Fatalf("resolveTarget(%+v) defaultPersonality = %q, want __gxx_personality_v0", tc.spec, rt.defaultPersonality)
		}
	}
}

// TestCrossTargetClangCompilesWindowsAndLinuxCOFFAndELF verifies that LLVM IR
// featuring Itanium landingpad/resume (both default and explicit personality),
// weak_odr globals/functions, preserve_mostcc, atomics, and relocations compiles
// cleanly to native COFF, ELF, and Mach-O objects at both -O0 and -O2.
func TestCrossTargetClangCompilesWindowsAndLinuxCOFFAndELF(t *testing.T) {
	b, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() == "" {
		t.Skip("clang not available; skipping cross-target object verification")
	}
	if maj := b.ClangMajorVersion(); maj > 0 && maj < 16 {
		t.Skipf("clang major %d < 16; skipping", maj)
	}

	cgu := lir.NewCGU("portability.cross", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	arr8 := cgu.AddArrayType(i8, 8)

	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "port.weak_rtti",
			TypeID:  i64,
			Linkage: lir.LinkWeakODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   8,
		},
		lir.Global{
			Sym:      "port.tls_slot",
			TypeID:   i64,
			Linkage:  lir.LinkInternal,
			Align:    8,
			TLSModel: lir.TLSGeneralDynamic,
		},
		lir.Global{
			Sym:     "port.reloc_tbl",
			TypeID:  arr8,
			Linkage: lir.LinkInternal,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 8),
			Relocs: []lir.Reloc{
				{Offset: 0, Sym: "port.weak_rtti", Kind: RelocAbsPtr},
			},
		},
	)

	// Function 1: invoke + landingpad with empty (default) personality + resume.
	// Regression test for LLVM SelectionDAGISel SIGTRAP at -O0 on x86_64-pc-windows-msvc
	// when __C_specific_handler was erroneously emitted alongside Itanium landingpad.
	fnDefEH := cgu.AddFunc(lir.FuncSpec{
		Sym: "port.defaultEH",
		Sig: lir.FuncSig{Results: []lir.TypeID{i32}},
	})
	d0 := fnDefEH.AddBlock()
	dCont := fnDefEH.AddBlock()
	dPad := fnDefEH.AddBlock()
	inv := fnDefEH.AddValue(d0, lir.OpCall, i32, 0, "ext.mayThrow")
	fnDefEH.SetBlock(d0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{dCont, dPad})
	fnDefEH.SetBlock(dCont, lir.BlockRet, []ssa.ValueID{inv}, nil)
	lp := fnDefEH.AddValue(dPad, lir.OpLandingPad, ptrT, 0, "")
	fnDefEH.Value(lp).AddFlags(lir.FlagCleanup)
	_ = fnDefEH.AddValue(dPad, lir.OpResume, voidT, 0, "", lp)
	fnDefEH.SetBlock(dPad, lir.BlockUnreachable, nil, nil)

	// Function 2: invoke + landingpad with explicit personality + weak_odr + preserve_mostcc.
	fnExpEH := cgu.AddFunc(lir.FuncSpec{
		Sym:     "port.explicitEH",
		Linkage: lir.LinkWeakODR,
		Vis:     lir.VisHidden,
		Sig: lir.FuncSig{
			CallConv: lir.CCPreserveMost,
			Params:   []lir.ParamSpec{{TypeID: ptrT}},
			Results:  []lir.TypeID{i64},
		},
	})
	e0 := fnExpEH.AddBlock()
	eCont := fnExpEH.AddBlock()
	ePad := fnExpEH.AddBlock()
	p0 := fnExpEH.AddValue(e0, lir.OpParam, ptrT, 0, "")
	c1 := fnExpEH.AddValue(e0, lir.OpConstInt, i64, 1, "")
	prev := fnExpEH.AddValue(e0, lir.OpAtomicRMW, i64, lir.PackAtomicRMW(lir.RMWAdd, lir.OrderAcqRel), "", p0, c1)
	inv2 := fnExpEH.AddValue(e0, lir.OpCall, voidT, 0, "ext.mayThrowVoid")
	fnExpEH.SetBlock(e0, lir.BlockInvoke, []ssa.ValueID{inv2}, []ssa.BlockID{eCont, ePad})
	fnExpEH.SetBlock(eCont, lir.BlockRet, []ssa.ValueID{prev}, nil)
	lp2 := fnExpEH.AddValue(ePad, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
	fnExpEH.Value(lp2).AddFlags(lir.FlagCleanup)
	_ = fnExpEH.AddValue(ePad, lir.OpResume, voidT, 0, "", lp2)
	fnExpEH.SetBlock(ePad, lir.BlockUnreachable, nil, nil)

	targets := []*target.Spec{
		{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"},
		{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"},
		{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"},
	}
	for _, spec := range targets {
		for _, optLvl := range []backend.OptLevel{backend.OptO0, backend.OptO2} {
			name := spec.GOOS + "_" + spec.GOARCH + "_O" + string('0'+byte(optLvl))
			t.Run(name, func(t *testing.T) {
				out, err := b.CompileCGU(cgu, backend.Options{
					Target:     spec,
					OptLevel:   optLvl,
					EmitIR:     true,
					EmitObject: true,
				})
				if err != nil {
					t.Fatalf("CompileCGU(%s) failed: %v", name, err)
				}
				if len(out.Object) == 0 {
					t.Fatalf("CompileCGU(%s) produced empty object", name)
				}
				if strings.Contains(out.IR, "__C_specific_handler") {
					t.Fatalf("unexpected __C_specific_handler in IR:\n%s", out.IR)
				}
			})
		}
	}
}
