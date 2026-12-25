package linker

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type crtModelMutant uint8

const (
	crtMutantNone crtModelMutant = iota
	crtMutantCRTNoneAllowsCInterop
	crtMutantHostOwnedEmitsMain
	crtMutantLinuxDirectLDDropsCRT
	crtMutantWindowsAllowsMixedCRT
	crtMutantWASISystemDropsCRT1
	crtMutantTargetCRTModeIgnored
	crtMutantTargetLibcIgnored
)

func (m crtModelMutant) String() string {
	switch m {
	case crtMutantNone:
		return "none"
	case crtMutantCRTNoneAllowsCInterop:
		return "crt_none_allows_c_interop"
	case crtMutantHostOwnedEmitsMain:
		return "host_owned_emits_main"
	case crtMutantLinuxDirectLDDropsCRT:
		return "linux_direct_ld_drops_crt"
	case crtMutantWindowsAllowsMixedCRT:
		return "windows_allows_mixed_crt"
	case crtMutantWASISystemDropsCRT1:
		return "wasi_system_drops_crt1"
	case crtMutantTargetCRTModeIgnored:
		return "target_crt_mode_ignored"
	case crtMutantTargetLibcIgnored:
		return "target_libc_ignored"
	default:
		return fmt.Sprintf("mutant(%d)", uint8(m))
	}
}

type matrixState struct {
	targetOS    string
	variant     string
	buildMode   BuildMode
	hasCInterop bool
	crtMode     CRTMode
	winCRTKind  string // "static" | "dynamic" | "mixed"
}

func (s matrixState) String() string {
	return fmt.Sprintf("os=%s(%s) mode=%s cinterop=%v crt=%s wincrt=%s",
		s.targetOS, s.variant, s.buildMode, s.hasCInterop, s.crtMode, s.winCRTKind)
}

func buildMatrixConfig(st matrixState) Config {
	cfg := Config{
		Output:      "out.bin",
		BuildMode:   st.buildMode,
		CRTMode:     st.crtMode,
		HasCInterop: st.hasCInterop,
		Inputs:      []Input{{Path: "main.o", Kind: InputObject}},
	}
	switch st.buildMode {
	case BuildModeCArchive:
		cfg.Output = "libout.a"
	case BuildModeCShared, BuildModePlugin:
		cfg.Output = "libout.so"
	}

	switch st.targetOS {
	case "darwin":
		cfg.Target = &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
		if st.buildMode == BuildModeCShared || st.buildMode == BuildModePlugin {
			cfg.Output = "libout.dylib"
		}
		if st.variant == "directLD" {
			cfg.Tools = &toolchain.NativeToolchain{Linker: "/usr/bin/ld", SDKPath: "/SDKs/MacOSX.sdk"}
		} else {
			cfg.Tools = &toolchain.NativeToolchain{Clang: "/usr/bin/clang"}
		}
	case "linux":
		cfg.Target = &target.Spec{GOOS: "linux", GOARCH: "amd64"}
		switch st.variant {
		case "clang":
			cfg.Tools = &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"}
		case "target_crt_none":
			cfg.Target.CRTMode = "none"
			cfg.Tools = &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"}
		case "target_crt_system":
			cfg.Target.CRTMode = "system"
			cfg.Tools = &toolchain.NativeToolchain{Linker: "ld.lld"}
		case "directLD_noCRT":
			cfg.Tools = &toolchain.NativeToolchain{Linker: "ld.lld"}
		case "directLD_withCRT":
			cfg.Tools = &toolchain.NativeToolchain{Linker: "ld.lld"}
			if isSharedMode(st.buildMode) {
				cfg.Inputs = []Input{{Path: "/usr/lib/crti.o"}, {Path: "main.o"}}
			} else {
				cfg.Inputs = []Input{{Path: "/usr/lib/Scrt1.o"}, {Path: "main.o"}}
			}
		}
	case "windows":
		cfg.Target = &target.Spec{GOOS: "windows", GOARCH: "amd64"}
		if st.buildMode == BuildModeExe {
			cfg.Output = "out.exe"
		} else if isSharedMode(st.buildMode) {
			cfg.Output = "out.dll"
		}
		cfg.Tools = &toolchain.NativeToolchain{Linker: "lld-link"}
		switch st.winCRTKind {
		case "static":
			cfg.WindowsCRT = WindowsCRTStatic
		case "dynamic":
			cfg.WindowsCRT = WindowsCRTDynamic
		case "mixed":
			cfg.WindowsCRT = WindowsCRTStatic
			cfg.Libs = []string{"libcmt.lib", "msvcrt.lib"}
		}
	case "wasip1":
		cfg.Target = &target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"}
		if st.buildMode != BuildModeCArchive {
			cfg.Output = "out.wasm"
		}
		if st.variant == "withSDK" {
			cfg.Tools = &toolchain.NativeToolchain{Linker: "wasm-ld", SDKPath: "/opt/wasi-sdk/share/wasi-sysroot"}
		} else {
			cfg.Tools = &toolchain.NativeToolchain{Linker: "wasm-ld"}
		}
	case "embedded":
		if st.variant == "picolibc" {
			cfg.Target = &target.Spec{
				GOOS: "linux", GOARCH: "arm", Triple: "thumbv7em-none-eabihf",
				BuildTags: []string{"cortexm", "baremetal", "linux", "arm"},
				Libc:      "picolibc",
			}
			cfg.Tools = &toolchain.NativeToolchain{Clang: "/opt/llvm/bin/clang"}
		} else {
			cfg.Target = &target.Spec{
				GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf",
				BuildTags: []string{"baremetal"}, Libc: "none", Linker: "ld.lld",
			}
			cfg.Tools = &toolchain.NativeToolchain{Linker: "ld.lld"}
		}
		if st.buildMode != BuildModeCArchive {
			cfg.Output = "fw.elf"
		}
	}
	return cfg
}

type crtEvalResult struct {
	effectiveCRT CRTMode
	emitMain     bool
	plan         *Plan
	err          error
}

// evalCRTState executes production ResolveCRTMode / ShouldEmitMain / PlanLink
// and optionally injects a single fault when mut != crtMutantNone to prove the
// invariant verifier catches every mutant deterministically.
func evalCRTState(st matrixState, mut crtModelMutant) crtEvalResult {
	cfg := buildMatrixConfig(st)
	effCRT, err := ResolveCRTMode(cfg)
	if err != nil {
		return crtEvalResult{err: err}
	}
	emitMain, err := ShouldEmitMain(cfg)
	if err != nil {
		return crtEvalResult{effectiveCRT: effCRT, err: err}
	}

	if mut == crtMutantHostOwnedEmitsMain && effCRT == CRTHostOwned {
		emitMain = true
	}

	// For production (crtMutantNone), call PlanLink completely unmodified.
	planCfg := cfg
	switch mut {
	case crtMutantCRTNoneAllowsCInterop:
		if effCRT == CRTNone && planCfg.HasCInterop {
			planCfg.HasCInterop = false
		}
	case crtMutantLinuxDirectLDDropsCRT:
		if st.targetOS == "linux" && st.variant == "directLD_noCRT" && effCRT == CRTSystem && st.buildMode != BuildModeCArchive {
			// Simulate broken directLD dropping CRT startup in CRTSystem mode.
			return crtEvalResult{
				effectiveCRT: effCRT,
				emitMain:     emitMain,
				plan:         planLinux(cfg, *cfg.Tools, CRTNone),
				err:          nil,
			}
		}
	case crtMutantWindowsAllowsMixedCRT:
		if st.targetOS == "windows" && st.winCRTKind == "mixed" {
			// Simulate broken Windows linker accepting mixed /MT + /MD libs.
			rawPlan := planWindows(cfg, *cfg.Tools, effCRT, WindowsCRTStatic)
			return crtEvalResult{
				effectiveCRT: effCRT,
				emitMain:     emitMain,
				plan:         rawPlan,
				err:          nil,
			}
		}
	case crtMutantWASISystemDropsCRT1:
		if st.targetOS == "wasip1" && st.variant == "withSDK" && effCRT == CRTSystem && st.buildMode != BuildModeCArchive {
			// Simulate broken WASI CRTSystem omitting crt1-command.o/crt1-reactor.o.
			return crtEvalResult{
				effectiveCRT: effCRT,
				emitMain:     emitMain,
				plan:         planWasm(cfg, *cfg.Tools, CRTNone),
				err:          nil,
			}
		}
	case crtMutantTargetCRTModeIgnored:
		if st.targetOS == "linux" && st.variant == "target_crt_none" && st.crtMode == CRTAuto {
			// Simulate bug: ignoring Target.CRTMode="none" when cfg.CRTMode==CRTAuto
			// (falling back to desktop CRTSystem / CRTHostOwned and bypassing CRTNone checks).
			noTargetCRT := *cfg.Target
			noTargetCRT.CRTMode = ""
			badCfg := cfg
			badCfg.Target = &noTargetCRT
			badCRT, _ := ResolveCRTMode(badCfg)
			badPlan, badErr := PlanLink(badCfg)
			return crtEvalResult{
				effectiveCRT: badCRT,
				emitMain:     emitMain,
				plan:         badPlan,
				err:          badErr,
			}
		}
	case crtMutantTargetLibcIgnored:
		if st.targetOS == "embedded" && st.variant == "picolibc" && st.crtMode == CRTAuto && st.buildMode == BuildModeExe {
			// Simulate old bug: ignoring Target.Libc on embedded CRTAuto (forcing CRTNone + -nostdlib).
			return crtEvalResult{
				effectiveCRT: CRTNone,
				emitMain:     emitMain,
				plan:         planEmbedded(cfg, *cfg.Tools, CRTNone),
				err:          nil,
			}
		}
	}

	plan, planErr := PlanLink(planCfg)
	return crtEvalResult{
		effectiveCRT: effCRT,
		emitMain:     emitMain,
		plan:         plan,
		err:          planErr,
	}
}

func checkCRTStateInvariants(st matrixState, res crtEvalResult) string {
	// Invariant (a): CRTHostOwned and non-exe build modes MUST NEVER emit main.
	if (res.effectiveCRT == CRTHostOwned || st.buildMode != BuildModeExe) && res.emitMain {
		return fmt.Sprintf("invariant(a) violated: %s emitted main (effectiveCRT=%s)", st, res.effectiveCRT)
	}

	// Invariant (c): CRTNone + HasCInterop MUST ALWAYS reject cleanly.
	if res.effectiveCRT == CRTNone && st.hasCInterop {
		if res.err == nil {
			return fmt.Sprintf("invariant(c) violated: %s allowed CRTNone with HasCInterop=true", st)
		}
		return ""
	}

	// Invariant (d): Windows mixed /MT + /MD MUST ALWAYS reject cleanly.
	if st.targetOS == "windows" && st.winCRTKind == "mixed" {
		if res.err == nil {
			return fmt.Sprintf("invariant(d) violated: %s allowed mixed Windows /MT + /MD CRT", st)
		}
		return ""
	}

	// Invariant (b): CRTSystem on Unix/Windows/WASI MUST guarantee libc CRT initialization
	// (or fail loudly when CRT objects/driver/SDK are absent).
	if res.effectiveCRT == CRTSystem && st.buildMode != BuildModeCArchive {
		switch st.targetOS {
		case "darwin":
			if res.err != nil {
				return fmt.Sprintf("invariant(b) violated: valid darwin CRTSystem failed: %s: %v", st, res.err)
			}
			if st.variant == "directLD" && !slices.Contains(res.plan.Args, "-lSystem") {
				return fmt.Sprintf("invariant(b) violated: darwin directLD CRTSystem missing -lSystem: %v", res.plan.Args)
			}
			if st.variant == "clang" && slices.Contains(res.plan.Args, "-nostdlib") {
				return fmt.Sprintf("invariant(b) violated: darwin clang CRTSystem emitted -nostdlib: %v", res.plan.Args)
			}
		case "linux":
			if st.variant == "directLD_noCRT" || st.variant == "target_crt_system" {
				if res.err == nil {
					return fmt.Sprintf("invariant(b) violated: linux directLD without CRT objects succeeded in CRTSystem: %s (tool=%s args=%v)", st, res.plan.Tool, res.plan.Args)
				}
				return ""
			}
			if res.err != nil {
				return fmt.Sprintf("invariant(b) violated: valid linux CRTSystem failed: %s: %v", st, res.err)
			}
			if st.variant == "clang" || st.variant == "target_crt_none" {
				if !isClangDriver(res.plan.Tool) || slices.Contains(res.plan.Args, "-nostdlib") {
					return fmt.Sprintf("invariant(b) violated: linux clang CRTSystem missing driver CRT: tool=%s args=%v", res.plan.Tool, res.plan.Args)
				}
			} else if st.variant == "directLD_withCRT" {
				if !hasExplicitLinuxCRTStartInputs(buildMatrixConfig(st).Inputs) && !hasExplicitLinuxSharedCRTInputs(buildMatrixConfig(st).Inputs) {
					return fmt.Sprintf("invariant(b) violated: linux directLD_withCRT missing CRT inputs: %s", st)
				}
			}
		case "windows":
			if res.err != nil {
				return fmt.Sprintf("invariant(b) violated: valid windows CRTSystem failed: %s: %v", st, res.err)
			}
			if st.winCRTKind == "static" {
				for _, want := range []string{"libcmt.lib", "libvcruntime.lib", "libucrt.lib"} {
					if !slices.Contains(res.plan.DirectArgs, want) {
						return fmt.Sprintf("invariant(b) violated: windows static CRTSystem missing %s: %v", want, res.plan.DirectArgs)
					}
				}
				if slices.Contains(res.plan.DirectArgs, "msvcrt.lib") {
					return fmt.Sprintf("invariant(b) violated: windows static CRTSystem leaked msvcrt.lib: %v", res.plan.DirectArgs)
				}
			} else if st.winCRTKind == "dynamic" {
				for _, want := range []string{"msvcrt.lib", "vcruntime.lib", "ucrt.lib"} {
					if !slices.Contains(res.plan.DirectArgs, want) {
						return fmt.Sprintf("invariant(b) violated: windows dynamic CRTSystem missing %s: %v", want, res.plan.DirectArgs)
					}
				}
				if slices.Contains(res.plan.DirectArgs, "libcmt.lib") {
					return fmt.Sprintf("invariant(b) violated: windows dynamic CRTSystem leaked libcmt.lib: %v", res.plan.DirectArgs)
				}
			}
		case "wasip1":
			if st.variant == "withoutSDK" {
				if res.err == nil {
					return fmt.Sprintf("invariant(b) violated: wasi CRTSystem without SDK or crt1.o succeeded: %s", st)
				}
				return ""
			}
			if res.err != nil {
				return fmt.Sprintf("invariant(b) violated: wasi CRTSystem with SDK failed: %s: %v", st, res.err)
			}
			wantCRT := "crt1-command.o"
			if isSharedMode(st.buildMode) {
				wantCRT = "crt1-reactor.o"
			}
			hasCRT := slices.ContainsFunc(res.plan.Args, func(a string) bool { return strings.HasSuffix(a, "/"+wantCRT) })
			if !hasCRT || !slices.Contains(res.plan.Args, "-lc") {
				return fmt.Sprintf("invariant(b) violated: wasi CRTSystem missing %s or -lc: %v", wantCRT, res.plan.Args)
			}
		case "embedded":
			if st.variant == "picolibc" {
				if res.err != nil {
					return fmt.Sprintf("invariant(b) violated: embedded picolibc CRTSystem failed: %s: %v", st, res.err)
				}
				if slices.Contains(res.plan.Args, "-nostdlib") {
					return fmt.Sprintf("invariant(b) violated: embedded picolibc CRTSystem emitted -nostdlib: %v", res.plan.Args)
				}
			} else {
				if res.err == nil {
					return fmt.Sprintf("invariant(b) violated: bare-metal embedded CRTSystem without libc succeeded: %s", st)
				}
				return ""
			}
		}
	}

	// Target.CRTMode must take precedence over CRTAuto defaults.
	if st.targetOS == "linux" && st.variant == "target_crt_none" && st.crtMode == CRTAuto {
		if res.effectiveCRT != CRTNone {
			return fmt.Sprintf("invariant(f) violated: linux Target.CRTMode=none with CRTAuto resolved to %s, want none", res.effectiveCRT)
		}
	}
	if st.targetOS == "linux" && st.variant == "target_crt_system" && st.crtMode == CRTAuto {
		if res.effectiveCRT != CRTSystem {
			return fmt.Sprintf("invariant(f) violated: linux Target.CRTMode=system with CRTAuto resolved to %s, want system", res.effectiveCRT)
		}
	}

	// Embedded picolibc with CRTAuto exe must auto-resolve to CRTSystem (not CRTNone).
	if st.targetOS == "embedded" && st.variant == "picolibc" && st.crtMode == CRTAuto && st.buildMode == BuildModeExe {
		if res.effectiveCRT != CRTSystem {
			return fmt.Sprintf("invariant(b) violated: embedded picolibc CRTAuto exe resolved to %s, want system", res.effectiveCRT)
		}
	}

	// Windows desktop CRTNone (without /NODEFAULTLIB or NoDefaultLibs) must omit
	// MSVC CRT libs while retaining Win32 OS import libs (kernel32.lib, bcrypt.lib),
	// and Windows CRTNone executables must emit /ENTRY:main when no entry is given.
	if st.targetOS == "windows" && res.effectiveCRT == CRTNone && st.buildMode != BuildModeCArchive && res.err == nil {
		for _, forbid := range []string{"libcmt.lib", "libvcruntime.lib", "libucrt.lib", "msvcrt.lib", "vcruntime.lib", "ucrt.lib"} {
			if slices.Contains(res.plan.DirectArgs, forbid) {
				return fmt.Sprintf("invariant(e) violated: windows CRTNone leaked MSVC CRT %s: %v", forbid, res.plan.DirectArgs)
			}
		}
		for _, want := range []string{"kernel32.lib", "bcrypt.lib"} {
			if !slices.Contains(res.plan.DirectArgs, want) {
				return fmt.Sprintf("invariant(e) violated: windows CRTNone dropped Win32 import lib %s: %v", want, res.plan.DirectArgs)
			}
		}
		if st.buildMode == BuildModeExe && !slices.Contains(res.plan.DirectArgs, "/ENTRY:main") {
			return fmt.Sprintf("invariant(e) violated: windows CRTNone exe missing /ENTRY:main: %v", res.plan.DirectArgs)
		}
	}

	// Valid non-error states must produce a concrete Plan without error.
	if res.err != nil {
		return fmt.Sprintf("unexpected error for valid state %s (effectiveCRT=%s): %v", st, res.effectiveCRT, res.err)
	}
	if res.plan == nil || res.plan.Tool == "" {
		return fmt.Sprintf("valid state %s produced empty plan", st)
	}
	return ""
}

func enumerateCRTMatrixStates() []matrixState {
	type targetVariant struct {
		os      string
		variant string
	}
	targetVariants := []targetVariant{
		{"darwin", "clang"},
		{"darwin", "directLD"},
		{"linux", "clang"},
		{"linux", "target_crt_none"},
		{"linux", "target_crt_system"},
		{"linux", "directLD_noCRT"},
		{"linux", "directLD_withCRT"},
		{"windows", "msvc"},
		{"wasip1", "withSDK"},
		{"wasip1", "withoutSDK"},
		{"embedded", "baremetal"},
		{"embedded", "picolibc"},
	}
	buildModes := []BuildMode{BuildModeExe, BuildModeCArchive, BuildModeCShared, BuildModePlugin}
	crtModes := []CRTMode{CRTAuto, CRTSystem, CRTNone, CRTHostOwned}
	cinterops := []bool{false, true}
	winCRTs := []string{"static", "dynamic", "mixed"}

	var states []matrixState
	for _, tv := range targetVariants {
		wModes := []string{"static"}
		if tv.os == "windows" {
			wModes = winCRTs
		}
		for _, bm := range buildModes {
			for _, ci := range cinterops {
				for _, cm := range crtModes {
					for _, wc := range wModes {
						states = append(states, matrixState{
							targetOS:    tv.os,
							variant:     tv.variant,
							buildMode:   bm,
							hasCInterop: ci,
							crtMode:     cm,
							winCRTKind:  wc,
						})
					}
				}
			}
		}
	}
	return states
}

// TestFormalCRTModeMatrixAndMutants exhaustively verifies all CRT/linker
// contract invariants across the full (TargetOS x Variant x BuildMode x
// HasCInterop x CRTMode x WindowsCRT) Cartesian product and proves 7 negative
// mutants are deterministically caught.
func TestFormalCRTModeMatrixAndMutants(t *testing.T) {
	states := enumerateCRTMatrixStates()
	if len(states) < 400 {
		t.Fatalf("expected >= 400 matrix states, got %d", len(states))
	}

	// 1. Production verification: 0 invariant violations across all states.
	var accepted, rejected int
	for _, st := range states {
		res := evalCRTState(st, crtMutantNone)
		if res.err == nil {
			accepted++
		} else {
			rejected++
		}
		if violation := checkCRTStateInvariants(st, res); violation != "" {
			t.Fatalf("production CRT invariant failure on %s: %s", st, violation)
		}
	}
	t.Logf("CRTMode exhaustive matrix verified: %d states (%d valid plans, %d gated rejections, 0 violations)",
		len(states), accepted, rejected)

	// 2. Negative mutants: every single mutant MUST be deterministically caught.
	mutants := []crtModelMutant{
		crtMutantCRTNoneAllowsCInterop,
		crtMutantHostOwnedEmitsMain,
		crtMutantLinuxDirectLDDropsCRT,
		crtMutantWindowsAllowsMixedCRT,
		crtMutantWASISystemDropsCRT1,
		crtMutantTargetCRTModeIgnored,
		crtMutantTargetLibcIgnored,
	}
	for _, mut := range mutants {
		caught := 0
		firstWitness := ""
		for _, st := range states {
			res := evalCRTState(st, mut)
			if v := checkCRTStateInvariants(st, res); v != "" {
				caught++
				if firstWitness == "" {
					firstWitness = v
				}
			}
		}
		if caught == 0 {
			t.Fatalf("negative mutant %s was NOT caught by invariant verifier", mut)
		}
		t.Logf("mutant %s deterministically caught (%d witnesses; first: %s)", mut, caught, firstWitness)
	}
}

func TestCRTEnumsParsingAndEdgeCases(t *testing.T) {
	// CRTMode and WindowsCRT enum stringers and parsers.
	if got := []string{CRTAuto.String(), CRTSystem.String(), CRTNone.String(), CRTHostOwned.String(), CRTMode(9).String()}; !slices.Equal(got, []string{"auto", "system", "none", "host-owned", "CRTMode(9)"}) {
		t.Fatalf("CRTMode.String() = %v", got)
	}
	if got := []string{WindowsCRTAuto.String(), WindowsCRTStatic.String(), WindowsCRTDynamic.String(), WindowsCRT(9).String()}; !slices.Equal(got, []string{"auto", "static", "dynamic", "WindowsCRT(9)"}) {
		t.Fatalf("WindowsCRT.String() = %v", got)
	}
	for _, tc := range []struct {
		in   string
		want CRTMode
	}{
		{"", CRTAuto}, {"auto", CRTAuto}, {"system", CRTSystem},
		{"none", CRTNone}, {"host-owned", CRTHostOwned}, {"host_owned", CRTHostOwned}, {"host", CRTHostOwned},
	} {
		if m, err := ParseCRTMode(tc.in); err != nil || m != tc.want {
			t.Fatalf("ParseCRTMode(%q) = (%v, %v), want (%v, nil)", tc.in, m, err, tc.want)
		}
	}
	if _, err := ParseCRTMode("bad"); err == nil {
		t.Fatal("expected ParseCRTMode(bad) error")
	}
	for _, tc := range []struct {
		in   string
		want WindowsCRT
	}{
		{"", WindowsCRTAuto}, {"auto", WindowsCRTAuto}, {"static", WindowsCRTStatic},
		{"/MT", WindowsCRTStatic}, {"dynamic", WindowsCRTDynamic}, {"/MD", WindowsCRTDynamic},
	} {
		if w, err := ParseWindowsCRT(tc.in); err != nil || w != tc.want {
			t.Fatalf("ParseWindowsCRT(%q) = (%v, %v), want (%v, nil)", tc.in, w, err, tc.want)
		}
	}
	if _, err := ParseWindowsCRT("bad"); err == nil {
		t.Fatal("expected ParseWindowsCRT(bad) error")
	}

	// Target.CRTMode and Target.WindowsCRT fallback resolution.
	in := []Input{{Path: "main.o"}}
	winSpec := &target.Spec{GOOS: "windows", GOARCH: "amd64", CRTMode: "system", WindowsCRT: "dynamic"}
	pWin, err := PlanLink(Config{Target: winSpec, Output: "a.exe", Inputs: in})
	if err != nil {
		t.Fatalf("PlanLink(win dynamic via target): %v", err)
	}
	assertContainsAll(t, pWin.DirectArgs, "msvcrt.lib", "vcruntime.lib", "ucrt.lib", "kernel32.lib", "bcrypt.lib")

	// Windows dynamic /MD vs static /MT ConfigDigest must differ; c-archive CRTMode must differ.
	pWinStatic, err := PlanLink(Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: in, WindowsCRT: WindowsCRTStatic})
	if err != nil {
		t.Fatalf("PlanLink(win static): %v", err)
	}
	if ConfigDigest(pWin) == ConfigDigest(pWinStatic) {
		t.Fatal("ConfigDigest must distinguish Windows /MD vs /MT")
	}
	arHost, err := PlanLink(Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Output: "liba.a", BuildMode: BuildModeCArchive, CRTMode: CRTHostOwned, Inputs: in})
	if err != nil {
		t.Fatalf("PlanLink(arHost): %v", err)
	}
	arNone, err := PlanLink(Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Output: "liba.a", BuildMode: BuildModeCArchive, CRTMode: CRTNone, Inputs: in})
	if err != nil {
		t.Fatalf("PlanLink(arNone): %v", err)
	}
	if ConfigDigest(arHost) == ConfigDigest(arNone) {
		t.Fatal("ConfigDigest must distinguish CRTMode on c-archive")
	}

	// WASI reactor (c-shared) with explicit CRTSystem + wasi-sdk uses crt1-reactor.o + --entry=_initialize + -lc.
	wasiReactor, err := PlanLink(Config{
		Target:    &target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"},
		Tools:     &toolchain.NativeToolchain{Linker: "wasm-ld", SDKPath: "/wasi-sdk"},
		Output:    "reactor.wasm",
		BuildMode: BuildModeCShared,
		CRTMode:   CRTSystem,
		Inputs:    in,
	})
	if err != nil {
		t.Fatalf("PlanLink(wasi reactor): %v", err)
	}
	assertContainsAll(t, wasiReactor.Args, "--entry=_initialize", "-L/wasi-sdk/lib/wasm32-wasip1", "/wasi-sdk/lib/wasm32-wasip1/crt1-reactor.o", "-lc")
	if slices.Contains(wasiReactor.Args, "--no-entry") {
		t.Fatalf("wasi reactor with CRTSystem must use --entry=_initialize, not --no-entry: %v", wasiReactor.Args)
	}

	// WASI64 command with wasi-sdk uses wasm64-wasip1/crt1-command.o.
	wasi64, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm64", Triple: "wasm64-unknown-wasip1"},
		Tools:  &toolchain.NativeToolchain{Linker: "wasm-ld", SDKPath: "/wasi-sdk"},
		Output: "cmd64.wasm",
		Inputs: in,
	})
	if err != nil {
		t.Fatalf("PlanLink(wasi64 command): %v", err)
	}
	assertContainsAll(t, wasi64.Args, "-mwasm64", "/wasi-sdk/lib/wasm64-wasip1/crt1-command.o", "-lc")

	// Embedded with explicit Target.Libc=newlib allows CRTSystem and omits -nostdlib on clang.
	embNewlib, err := PlanLink(Config{
		Target:  &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf", Libc: "newlib"},
		Tools:   &toolchain.NativeToolchain{Clang: "/opt/llvm/bin/clang"},
		Output:  "fw.elf",
		CRTMode: CRTSystem,
		Inputs:  in,
	})
	if err != nil {
		t.Fatalf("PlanLink(embedded newlib CRTSystem): %v", err)
	}
	if slices.Contains(embNewlib.Args, "-nostdlib") {
		t.Fatalf("embedded CRTSystem with newlib must omit -nostdlib: %v", embNewlib.Args)
	}

	// Negative validation cases.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"invalid_crt_mode", Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Output: "a", Inputs: in, CRTMode: CRTMode(99)}},
		{"invalid_target_crt_mode", Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64", CRTMode: "bogus"}, Output: "a", Inputs: in}},
		{"invalid_win_crt", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: in, WindowsCRT: WindowsCRT(99)}},
		{"invalid_target_win_crt", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", WindowsCRT: "bogus"}, Output: "a.exe", Inputs: in}},
		{"crt_none_explicit_libc", Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Output: "a", Inputs: in, CRTMode: CRTNone, Libs: []string{"c"}}},
		{"linux_crt_system_nostdlib", Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Tools: &toolchain.NativeToolchain{Clang: "clang"}, Output: "a", Inputs: in, CRTMode: CRTSystem, ExtraFlags: []string{"-nostdlib"}}},
		{"darwin_crt_system_nostdlib", Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, Output: "a", Inputs: in, CRTMode: CRTSystem, ExtraFlags: []string{"-nostdlib"}}},
		{"windows_crt_system_nodefaultlib", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: in, CRTMode: CRTSystem, ExtraFlags: []string{"/NODEFAULTLIB"}}},
		{"windows_static_vs_dynamic_flag", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: in, WindowsCRT: WindowsCRTStatic, ExtraFlags: []string{"/DEFAULTLIB:msvcrt.lib"}}},
		{"windows_dynamic_vs_static_lib", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: in, WindowsCRT: WindowsCRTDynamic, Libs: []string{"libcmt.lib"}}},
	} {
		if _, err := PlanLink(tc.cfg); err == nil {
			t.Errorf("%s: expected PlanLink error, got nil", tc.name)
		}
	}
	if _, err := ShouldEmitMain(Config{}); err == nil {
		t.Fatal("expected ShouldEmitMain(nil target) error")
	}
}
