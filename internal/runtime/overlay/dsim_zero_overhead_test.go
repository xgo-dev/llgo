package overlay_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func auditDefaultBuildNoDSimIR(ir string, requiredSyms []string) []string {
	var errs []string
	for _, needle := range []string{
		`@"runtime.rtDSim"`,
		"rtti.type.runtime.dsim",
	} {
		if strings.Contains(ir, needle) {
			errs = append(errs, fmt.Sprintf("default LLVM IR unexpectedly references %s", needle))
		}
	}
	seenRequired := make(map[string]bool, len(requiredSyms))
	var curFunc string
	inNonDSimFunc := false
	for _, line := range strings.Split(ir, "\n") {
		if strings.HasPrefix(line, "define ") {
			curFunc = ""
			inNonDSimFunc = false
			if at := strings.Index(line, `@"`); at >= 0 {
				rest := line[at+2:]
				if end := strings.IndexByte(rest, '"'); end > 0 {
					curFunc = rest[:end]
					seenRequired[curFunc] = true
					if !strings.HasPrefix(curFunc, "runtime.dsim") && !strings.HasPrefix(curFunc, "runtime.rtDSim") {
						inNonDSimFunc = true
					}
				}
			}
			continue
		}
		if line == "}" {
			inNonDSimFunc = false
			curFunc = ""
			continue
		}
		if inNonDSimFunc && (strings.Contains(line, "dsim") || strings.Contains(line, "DSim")) {
			errs = append(errs, fmt.Sprintf("default LLVM IR func %s unexpectedly references dsim: %s", curFunc, strings.TrimSpace(line)))
		}
	}
	for _, sym := range requiredSyms {
		if !seenRequired[sym] {
			errs = append(errs, fmt.Sprintf("default LLVM IR missing expected hot-path func %s", sym))
		}
	}
	return errs
}

func auditDSimEnabledTarget(t *testing.T, be backend.Backend, spec *target.Spec, triple string) {
	t.Helper()
	dsimCGU := compileRuntimeOverlayWithTags(t, spec, gc.ProfilePrecise, coro.ModeStackless, []string{"llgo_dsim"}, "")
	hasState := false
	for _, g := range dsimCGU.Globals {
		if g.Sym == "runtime.rtDSim" {
			hasState = true
		}
		if g.Sym == "runtime.$gcRoots" {
			for _, rel := range g.Relocs {
				if strings.Contains(rel.Sym, "DSim") || strings.Contains(rel.Sym, "dsim") {
					t.Errorf("[%s] llgo_dsim leaked %s into runtime.$gcRoots", triple, rel.Sym)
				}
			}
		}
	}
	if !hasState {
		t.Fatalf("[%s] llgo_dsim CGU missing runtime.rtDSim global", triple)
	}

	// Verify zero write barriers emitted inside any runtime.dsim* / rtDSim* function.
	for _, fn := range dsimCGU.Funcs {
		if fn == nil || (!strings.HasPrefix(fn.Spec.Sym, "runtime.dsim") && !strings.HasPrefix(fn.Spec.Sym, "runtime.rtDSim")) {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpCall && (strings.Contains(v.AuxSym, "gcWriteBarrier") || strings.Contains(v.AuxSym, "StorePtrWB") || strings.Contains(v.AuxSym, "StoreRelaxedPtrWB")) {
					t.Errorf("[%s] llgo_dsim func %s emitted forbidden write barrier %s", triple, fn.Spec.Sym, v.AuxSym)
				}
			}
		}
	}

	out, cerr := be.CompileCGU(dsimCGU, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitIR: true})
	if cerr != nil {
		t.Fatalf("CompileCGU(llgo_dsim %s): %v", triple, cerr)
	}
	if !strings.Contains(out.IR, `@"runtime.rtDSim"`) {
		t.Errorf("[%s] llgo_dsim -O2 IR missing @\"runtime.rtDSim\"", triple)
	}
}

func auditFuncNoDSimAsm(fn *asmFunc) []string {
	var errs []string
	for bi := range fn.blocks {
		if fn.blockHasSym(bi, "rtDSim") {
			errs = append(errs, fmt.Sprintf("%s block %d references rtDSim", fn.name, bi))
		}
		for _, in := range fn.blocks[bi].insts {
			if strings.Contains(in.callee, "dsim") || strings.Contains(in.callee, "DSim") {
				errs = append(errs, fmt.Sprintf("%s calls %s", fn.name, in.callee))
			}
		}
	}
	return errs
}

// TestOverlayDSimBuildTagSelectionAndZeroOverheadGate verifies:
//  1. Default builds select dsim_off.go + dsim_off_sched.go (never dsim_on.go)
//     and emit ZERO rtDSim globals, ZERO dsim symbols/calls in LIR, LLVM -O2
//     IR, and real clang -O2 -S ASM across all scheduler/allocator/OS hot paths.
//  2. -tags=llgo_dsim builds on hosted OS targets select dsim_on.go,
//     dsim_sched.go, dsim_oracle.go, and dsim_os_<os>.go, compile cleanly to
//     valid LIR and LLVM -O2 IR, emit ZERO write barriers in dsim functions,
//     and introduce ZERO pointer-bearing runtime globals in runtime.$gcRoots.
//  3. Bare-metal and Wasm targets cleanly fall back to dsim_off.go even when
//     -tags=llgo_dsim is supplied.
func TestOverlayDSimBuildTagSelectionAndZeroOverheadGate(t *testing.T) {
	t.Parallel()
	be := getSharedLLVMBackend(t)

	// 1. Overlay file selection matrix across hosted, wasm, and bare-metal targets.
	t.Run("SelectionMatrix", func(t *testing.T) {
		t.Parallel()
		hosted := []struct {
			goos, goarch string
			wantOSFile   string
		}{
			{"darwin", "arm64", "dsim_os_darwin.go"},
			{"linux", "amd64", "dsim_os_linux.go"},
			{"windows", "amd64", "dsim_os_windows.go"},
		}
		for _, hc := range hosted {
			spec := &target.Spec{GOOS: hc.goos, GOARCH: hc.goarch}
			basePS, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27})
			if err != nil {
				t.Fatalf("Resolve(base %s/%s): %v", hc.goos, hc.goarch, err)
			}
			dsimPS, err := overlay.Resolve("runtime", overlay.Config{
				Target:    spec,
				GoMinor:   27,
				BuildTags: []string{"llgo_dsim"},
			})
			if err != nil {
				t.Fatalf("Resolve(dsim %s/%s): %v", hc.goos, hc.goarch, err)
			}
			baseNames := sourceNames(basePS)
			dsimNames := sourceNames(dsimPS)

			if !slices.Contains(baseNames, "dsim_off.go") || !slices.Contains(baseNames, "dsim_off_sched.go") {
				t.Errorf("%s/%s default missing dsim_off*.go", hc.goos, hc.goarch)
			}
			for _, forbid := range []string{"dsim_on.go", "dsim_sched.go", "dsim_oracle.go", hc.wantOSFile} {
				if slices.Contains(baseNames, forbid) {
					t.Errorf("%s/%s default unexpectedly included %s", hc.goos, hc.goarch, forbid)
				}
			}
			for _, want := range []string{"dsim_on.go", "dsim_sched.go", "dsim_oracle.go", hc.wantOSFile} {
				if !slices.Contains(dsimNames, want) {
					t.Errorf("%s/%s llgo_dsim missing %s", hc.goos, hc.goarch, want)
				}
			}
			if slices.Contains(dsimNames, "dsim_off.go") || slices.Contains(dsimNames, "dsim_off_sched.go") {
				t.Errorf("%s/%s llgo_dsim unexpectedly included dsim_off*.go", hc.goos, hc.goarch)
			}
			if basePS.Hash == dsimPS.Hash {
				t.Errorf("%s/%s default and llgo_dsim hashes must differ", hc.goos, hc.goarch)
			}
		}

		// Wasm and bare-metal fall back to dsim_off.go cleanly even with -tags=llgo_dsim.
		for _, tc := range []struct {
			name      string
			spec      *target.Spec
			gcProf    string
			sched     string
			wantSched bool
		}{
			{"wasip1_wasm", &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, "", "", true},
			{"baremetal_nogc_none", &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, "nogc", "none", false},
			{"baremetal_compact_coop", &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, "compact", "cooperative", true},
		} {
			ps, err := overlay.Resolve("runtime", overlay.Config{
				Target:    tc.spec,
				GoMinor:   27,
				GCProfile: tc.gcProf,
				Scheduler: tc.sched,
				BuildTags: []string{"llgo_dsim"},
			})
			if err != nil {
				t.Fatalf("Resolve(%s): %v", tc.name, err)
			}
			names := sourceNames(ps)
			if !slices.Contains(names, "dsim_off.go") {
				t.Errorf("%s with llgo_dsim missing dsim_off.go", tc.name)
			}
			if tc.wantSched && !slices.Contains(names, "dsim_off_sched.go") {
				t.Errorf("%s with llgo_dsim missing dsim_off_sched.go", tc.name)
			}
			if slices.Contains(names, "dsim_on.go") {
				t.Errorf("%s with llgo_dsim unexpectedly included dsim_on.go", tc.name)
			}
		}
	})

	// 2. Normal build zero-overhead proof + llgo_dsim clean compile & WB/root audit.
	for _, tc := range []struct {
		goos, goarch string
		triple       string
		arch         asmArch
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64},
	} {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)

			t.Run("default_zero_overhead", func(t *testing.T) {
				t.Parallel()
				art := getSharedRuntimeAsmFixture(t, spec, tc.arch)
				for _, g := range art.cgu.Globals {
					if strings.Contains(g.Sym, "rtDSim") || strings.Contains(g.Sym, "dsim") {
						t.Errorf("[%s] default CGU unexpectedly defines global %s", tc.triple, g.Sym)
					}
				}
				hotSyms := []string{
					"runtime.rtStepG",
					"runtime.rtStepGResume",
					"runtime.goreadyMode",
					"runtime.pRunqPut",
					"runtime.pRunqGet",
					"runtime.rtWakeP",
					"runtime.rtFindRunnableFast",
					"runtime.gcAllocObject",
					"runtime.Gosched",
					"runtime.osNanotime",
					"runtime.osFutexWait",
					"runtime.osFutexWake",
				}
				for _, fn := range art.cgu.Funcs {
					if fn == nil || strings.HasPrefix(fn.Spec.Sym, "runtime.dsim") || strings.HasPrefix(fn.Spec.Sym, "runtime.rtDSim") {
						continue
					}
					for bi := range fn.NumBlocks() {
						blk := fn.BlockAt(bi)
						for vi := range blk.NumValues() {
							aux := blk.Value(vi).AuxSym
							if strings.Contains(aux, "rtDSim") || strings.Contains(aux, "dsim") {
								t.Errorf("[%s] default LIR %s unexpectedly references %s", tc.triple, fn.Spec.Sym, aux)
							}
						}
					}
				}
				for _, sym := range hotSyms {
					if art.cgu.Func(sym) == nil {
						t.Fatalf("[%s] missing LIR func %s", tc.triple, sym)
					}
				}
				for _, e := range auditDefaultBuildNoDSimIR(art.ir, hotSyms) {
					t.Errorf("[%s] %s", tc.triple, e)
				}
				if art.skipReason != "" {
					return
				}
				for _, sym := range hotSyms {
					fn, ferr := art.index.parseFunc(sym)
					if ferr != nil {
						t.Fatalf("[%s] parseAsmFunc(%s): %v", tc.triple, sym, ferr)
					}
					for _, e := range auditFuncNoDSimAsm(fn) {
						t.Errorf("[%s] %s", tc.triple, e)
					}
				}
			})

			t.Run("dsim_enabled_compile_and_audit", func(t *testing.T) {
				t.Parallel()
				auditDSimEnabledTarget(t, be, spec, tc.triple)
			})
		})
	}

	// 3. Windows amd64 compile-verify for -tags=llgo_dsim (covers dsim_os_windows.go).
	t.Run("windows_amd64_dsim_enabled", func(t *testing.T) {
		t.Parallel()
		winSpec := resolveSpec(t, "windows", "amd64")
		auditDSimEnabledTarget(t, be, winSpec, "x86_64-pc-windows-msvc")
	})
}
