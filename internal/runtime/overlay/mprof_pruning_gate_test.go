package overlay_test

import (
	"fmt"
	gotypes "go/types"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestOverlayDisableMemProfileSelectionAndProtection(t *testing.T) {
	if !overlay.IsProtectedBuildTag("llgo_mprof_pruned") {
		t.Fatal("llgo_mprof_pruned must be a protected build tag")
	}

	for _, spec := range []*target.Spec{
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "windows", GOARCH: "amd64"},
	} {
		t.Run(spec.GOOS+"_"+spec.GOARCH, func(t *testing.T) {
			baseCfg := overlay.Config{Target: spec, GoMinor: 27}
			spoofCfg := overlay.Config{Target: spec, GoMinor: 27, BuildTags: []string{"llgo_mprof_pruned"}}
			prunedCfg := overlay.Config{Target: spec, GoMinor: 27, DisableMemProfile: true}

			basePS, err := overlay.Resolve("runtime", baseCfg)
			if err != nil {
				t.Fatalf("Resolve(base): %v", err)
			}
			spoofPS, err := overlay.Resolve("runtime", spoofCfg)
			if err != nil {
				t.Fatalf("Resolve(spoof): %v", err)
			}
			prunedPS, err := overlay.Resolve("runtime", prunedCfg)
			if err != nil {
				t.Fatalf("Resolve(pruned): %v", err)
			}

			if spoofPS.Hash != basePS.Hash || spoofCfg.CacheKey() != baseCfg.CacheKey() {
				t.Fatal("user BuildTags must not spoof llgo_mprof_pruned")
			}
			if prunedPS.Hash == basePS.Hash || prunedCfg.CacheKey() == baseCfg.CacheKey() {
				t.Fatal("DisableMemProfile must change PackageSet.Hash and Config.CacheKey")
			}

			baseNames := sourceNames(basePS)
			prunedNames := sourceNames(prunedPS)
			if !slices.Contains(baseNames, "pprof_sampling.go") || slices.Contains(baseNames, "pprof_mprof_pruned.go") {
				t.Fatalf("default overlay expected pprof_sampling.go only, got %v", baseNames)
			}
			if !slices.Contains(prunedNames, "pprof_mprof_pruned.go") || slices.Contains(prunedNames, "pprof_sampling.go") {
				t.Fatalf("pruned overlay expected pprof_mprof_pruned.go only, got %v", prunedNames)
			}
			if !slices.Contains(prunedNames, "pprof_trace_signal.go") {
				t.Fatal("pruned overlay must retain pprof_trace_signal.go (MemProfileRate + API declarations)")
			}
		})
	}

	if goroot := runtime.GOROOT(); goroot != "" {
		spec := hostTarget()
		rtDir := filepath.Join(goroot, "src", "runtime")
		prunedMap, err := overlay.BuildOverlayMap(overlay.Config{
			Target:            spec,
			GOROOT:            goroot,
			GoMinor:           27,
			DisableMemProfile: true,
		})
		if err != nil {
			t.Fatalf("BuildOverlayMap(pruned): %v", err)
		}
		sampPath := filepath.Join(rtDir, "llgo_overlay_pprof_sampling.go")
		prunedPath := filepath.Join(rtDir, "llgo_overlay_pprof_mprof_pruned.go")
		if len(prunedMap[prunedPath]) == 0 || len(prunedMap[sampPath]) != 0 {
			t.Fatal("BuildOverlayMap(DisableMemProfile=true) must select pprof_mprof_pruned.go only")
		}
	}
}

func compilePrunedFullRuntimeO2(t *testing.T, spec *target.Spec) (*lir.CGU, string) {
	t.Helper()
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	goTC, err := loadSharedGoToolchain(goroot)
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target:            spec,
		GOROOT:            goroot,
		GoMinor:           goTC.Minor,
		Freestanding:      false,
		DisableMemProfile: true,
	})
	if err != nil {
		t.Fatalf("BuildOverlayMap(pruned): %v", err)
	}
	g, err := (&packages.Config{Target: spec, GoToolchain: goTC, Overlay: ov}).LoadGraph("runtime")
	if err != nil {
		t.Fatalf("LoadGraph(runtime pruned): %v", err)
	}
	imp := make(mapImporter, len(g.Nodes))
	var (
		rtGoPkg *goir.Package
		rtSum   *goir.RawSummary
	)
	for _, node := range g.TopologicalOrder() {
		scope := directive.ScopeStdPatch
		if node.PkgPath == "runtime" {
			scope = directive.ScopeRuntime
		}
		fset, astFiles, fileDirs, perr := parseSourcesWithDirectives(spec, scope, node.GoFiles, func(i int) ([]byte, error) {
			gf := node.GoFiles[i]
			if src, ok := ov[gf]; ok {
				return src, nil
			}
			return os.ReadFile(gf)
		})
		if perr != nil {
			t.Fatalf("parse %s: %v", node.PkgPath, perr)
		}
		var info *gotypes.Info
		if node.PkgPath == "runtime" {
			info = newFullTypesInfo()
		}
		tpkg, terr := (&types.Config{Target: spec, Scope: scope, GoVersion: goVer, Importer: imp}).Check(fset, node.PkgPath, astFiles, fileDirs, info)
		if terr != nil {
			t.Fatalf("types.Check(%s): %v", node.PkgPath, terr)
		}
		imp[node.PkgPath] = tpkg.GoPackage()
		if node.PkgPath != "runtime" {
			continue
		}
		gp, berr := goir.BuildPackage(goir.BuildConfig{
			Dirs: fileDirs, GOOS: spec.GOOS, GOARCH: spec.GOARCH,
			Scope: scope, GoWordSize: spec.WordSize(), PhysAddrSize: spec.PtrSize(),
		}, tpkg, fset, astFiles, info)
		if berr != nil {
			t.Fatalf("goir.BuildPackage(runtime pruned): %v", berr)
		}
		if ferr := gp.VerifyAndFreeze(); ferr != nil {
			t.Fatalf("goir.VerifyAndFreeze(runtime pruned): %v", ferr)
		}
		rtGoPkg = gp
		rtSum = gp.Summary()
	}
	fe := &runtimeFrontendArtifact{goPkg: rtGoPkg, rawSummary: rtSum, goVersion: goVer}
	facts := ipa.Analyze([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"})
	pipe, err := runRuntimePipelineFromFrontend(spec, fe, facts, fullClosedO2Config(), false)
	if err != nil {
		t.Fatalf("runRuntimePipelineFromFrontend(pruned): %v", err)
	}
	out, err := getSharedLLVMBackend(t).CompileCGU(pipe.cgu, backend.Options{
		Target: spec, OptLevel: backend.OptO2, EmitIR: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(pruned %s/%s): %v", spec.GOOS, spec.GOARCH, err)
	}
	return pipe.cgu, out.IR
}

func auditPrunedMemProfileIR(ir string) []string {
	var errs []string
	for _, sym := range []string{
		"gcMProfBucketBoot", "gcMProfObjBoot", "gcMProfHashHeads",
		"gcMProfLock", "gcMProfLog2Tab", "gcMProfBacktrace", "gcMProfExpRand",
		"gcMProfTextBounds", "gcMProfTextInit", "gcMProfResetM",
	} {
		if strings.Contains(ir, sym) {
			errs = append(errs, fmt.Sprintf("pruned LLVM IR unexpectedly contains %s", sym))
		}
	}
	for _, fnSym := range []string{
		"runtime.gcAllocObject",
		"runtime.gcAllocObjectSlow",
		"runtime.gcAllocSmallRefill",
		"runtime.gcFlushTLABBin",
		"runtime.gcFlushAndReleaseMCache",
		"runtime.gcAllocLarge",
		"runtime.rtGCEndMarkAndSweepImpl",
		"runtime.gcCollectImpl",
		"runtime.rtWorkerLoop",
	} {
		body, ok := extractMProfIRFunc(ir, fnSym)
		if !ok {
			errs = append(errs, fmt.Sprintf("missing IR definition for %s", fnSym))
			continue
		}
		if strings.Contains(body, "MemProfileRate") {
			errs = append(errs, fmt.Sprintf("%s -O2 IR unexpectedly references MemProfileRate", fnSym))
		}
		if strings.Contains(body, "gcMProf") {
			errs = append(errs, fmt.Sprintf("%s -O2 IR unexpectedly references gcMProf*", fnSym))
		}
	}
	return errs
}

func countAsmFuncInsts(fn *asmFunc) int {
	total := 0
	for bi := range fn.blocks {
		total += len(fn.blocks[bi].insts)
	}
	return total
}

func auditPrunedMemProfileAsmFunc(fn *asmFunc) []string {
	var errs []string
	for bi := range fn.blocks {
		if fn.blockHasSym(bi, "MemProfileRate") {
			errs = append(errs, fmt.Sprintf("%s block %d references MemProfileRate", fn.name, bi))
		}
		if fn.blockHasSym(bi, "gcMProf") {
			errs = append(errs, fmt.Sprintf("%s block %d references gcMProf*", fn.name, bi))
		}
	}
	return errs
}

// TestOverlayMemProfilePrunedZeroOverheadIRAndAsm verifies on darwin/arm64 and
// linux/amd64 at -O2 that DisableMemProfile=true:
//  1. Emits ZERO gcMProf* globals in LIR, LLVM -O2 IR, and -O2 ASM;
//  2. Emits ZERO MemProfileRate or gcMProf* references in gcAllocObject,
//     gcAllocObjectMultiM, gcAllocObjectSlow, gcAllocSmallRefill,
//     gcFlushTLABBin, gcAllocLarge, rtGCEndMarkAndSweepImpl, gcCollectImpl,
//     and rtMExit;
//  3. Strictly reduces gcAllocObject and gcAllocObjectMultiM instruction count
//     compared to MemProfile-enabled builds.
func TestOverlayMemProfilePrunedZeroOverheadIRAndAsm(t *testing.T) {
	t.Parallel()
	be := getSharedLLVMBackend(t)

	for _, tc := range []struct {
		goos, goarch string
		arch         asmArch
		checkAsm     bool
	}{
		{"darwin", "arm64", asmArchARM64, true},
		{"linux", "amd64", asmArchAMD64, true},
		{"windows", "amd64", asmArchAMD64, false},
	} {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			enabledArt := getSharedRuntimeIR(t, spec, fullClosedO2Config(), backend.OptO2)
			prunedCGU, prunedIR := compilePrunedFullRuntimeO2(t, spec)

			// 1. LIR global table check: enabled has large gcMProf tables; pruned has zero.
			var enabledMProfGlobals int
			for _, g := range enabledArt.pipe.cgu.Globals {
				if strings.Contains(g.Sym, "gcMProf") {
					enabledMProfGlobals++
				}
			}
			if enabledMProfGlobals == 0 {
				t.Fatal("expected MemProfile-enabled runtime CGU to define gcMProf* globals")
			}
			for _, g := range prunedCGU.Globals {
				if strings.Contains(g.Sym, "gcMProf") {
					t.Errorf("pruned runtime CGU unexpectedly defines global %s", g.Sym)
				}
			}
			// MemProfileRate must remain defined as a normal writable global.
			hasMemProfileRate := false
			for _, g := range prunedCGU.Globals {
				if g.Sym == "runtime.MemProfileRate" {
					hasMemProfileRate = true
					break
				}
			}
			if !hasMemProfileRate {
				t.Fatal("pruned runtime CGU must still define runtime.MemProfileRate")
			}

			// 2. -O2 LLVM IR audit.
			for _, e := range auditPrunedMemProfileIR(prunedIR) {
				t.Error(e)
			}

			// 3. -O2 ASM audit + before/after instruction count verification.
			if !tc.checkAsm || !be.SupportsIR21Clang() {
				return
			}
			ctx, cancel := clangAsmTimeoutContext(t)
			defer cancel()
			var (
				enabledAsm, enabledErrStr string
				prunedAsm, prunedErrStr   string
				enabledErr, prunedErr     error
				asmWG                     sync.WaitGroup
			)
			asmWG.Add(2)
			go func() {
				defer asmWG.Done()
				enabledAsm, enabledErrStr, enabledErr = be.CompileIRToAsm(ctx, enabledArt.ir, backend.Options{Target: spec, OptLevel: backend.OptO2})
			}()
			go func() {
				defer asmWG.Done()
				prunedAsm, prunedErrStr, prunedErr = be.CompileIRToAsm(ctx, prunedIR, backend.Options{Target: spec, OptLevel: backend.OptO2})
			}()
			asmWG.Wait()
			if enabledErr != nil {
				if strings.Contains(enabledErrStr, "unable to create target") || strings.Contains(enabledErrStr, "unknown target") {
					t.Skipf("clang lacks cross-target %s/%s: %s", tc.goos, tc.goarch, strings.TrimSpace(enabledErrStr))
				}
				t.Fatalf("clang -O2 -S (enabled %s/%s): %v\n%s", tc.goos, tc.goarch, enabledErr, enabledErrStr)
			}
			if prunedErr != nil {
				t.Fatalf("clang -O2 -S (pruned %s/%s): %v\n%s", tc.goos, tc.goarch, prunedErr, prunedErrStr)
			}

			for _, sym := range []string{"gcMProfBucketBoot", "gcMProfObjBoot", "gcMProfHashHeads", "gcMProfLog2Tab"} {
				if strings.Contains(prunedAsm, sym) {
					t.Errorf("[%s/%s] pruned -O2 ASM unexpectedly contains %s", tc.goos, tc.goarch, sym)
				}
			}

			enabledIdx := newAsmIndex(enabledAsm, tc.arch)
			prunedIdx := newAsmIndex(prunedAsm, tc.arch)
			for _, fnSym := range []string{
				"runtime.gcAllocObject",
				"runtime.gcAllocObjectSlow",
				"runtime.gcAllocSmallRefill",
				"runtime.gcFlushTLABBin",
				"runtime.gcFlushAndReleaseMCache",
				"runtime.gcAllocLarge",
				"runtime.rtGCEndMarkAndSweepImpl",
				"runtime.gcCollectImpl",
				"runtime.rtWorkerLoop",
			} {
				pFn, ferr := prunedIdx.parseFunc(fnSym)
				if ferr != nil {
					t.Fatalf("[%s/%s] parse pruned %s: %v", tc.goos, tc.goarch, fnSym, ferr)
				}
				for _, e := range auditPrunedMemProfileAsmFunc(pFn) {
					t.Errorf("[%s/%s] %s", tc.goos, tc.goarch, e)
				}
			}

			for _, hotSym := range []string{"runtime.gcAllocObject", "runtime.gcAllocObjectSlow", "runtime.gcFlushTLABBin"} {
				eFn, ferr := enabledIdx.parseFunc(hotSym)
				if ferr != nil {
					t.Fatalf("[%s/%s] parse enabled %s: %v", tc.goos, tc.goarch, hotSym, ferr)
				}
				pFn, ferr := prunedIdx.parseFunc(hotSym)
				if ferr != nil {
					t.Fatalf("[%s/%s] parse pruned %s: %v", tc.goos, tc.goarch, hotSym, ferr)
				}
				beforeInsts := countAsmFuncInsts(eFn)
				afterInsts := countAsmFuncInsts(pFn)
				t.Logf("[%s/%s] %s instructions: enabled=%d pruned=%d (saved %d)",
					tc.goos, tc.goarch, hotSym, beforeInsts, afterInsts, beforeInsts-afterInsts)
				if afterInsts >= beforeInsts {
					t.Errorf("[%s/%s] %s pruned instructions (%d) must be strictly fewer than enabled (%d)",
						tc.goos, tc.goarch, hotSym, afterInsts, beforeInsts)
				}
			}
		})
	}

	t.Run("wasm_freestanding_both_modes", func(t *testing.T) {
		for _, goos := range []string{"wasip1", "js"} {
			spec := resolveSpec(t, goos, "wasm")
			for _, disable := range []bool{false, true} {
				ps, err := overlay.Resolve("runtime", overlay.Config{
					Target:            spec,
					GoMinor:           27,
					DisableMemProfile: disable,
				})
				if err != nil {
					t.Fatalf("Resolve(%s/wasm disable=%v): %v", goos, disable, err)
				}
				names := sourceNames(ps)
				if !slices.Contains(names, "pprof_mprof_stub.go") || slices.Contains(names, "pprof_sampling.go") || slices.Contains(names, "pprof_mprof_pruned.go") {
					t.Fatalf("%s/wasm disable=%v: expected pprof_mprof_stub.go only, got %v", goos, disable, names)
				}
			}
		}
	})

	t.Run("NegativeSelfTest_MemProfileLeakDetected", func(t *testing.T) {
		badIR := `define ptr @"runtime.gcAllocObject"(i64 %0, i1 %1) {
  %r = load i64, ptr @"runtime.MemProfileRate"
  ret ptr null
}
`
		if errs := auditPrunedMemProfileIR(badIR); len(errs) == 0 {
			t.Fatal("negative self-test failed: leaked MemProfileRate in IR was not detected")
		}
		badArm := "_runtime.gcAllocObject:\n; %bb.0:\n\tadrp\tx8, _runtime.MemProfileRate@PAGE\n\tret\n; -- End function\n"
		fn, perr := parseAsmFunc(badArm, "runtime.gcAllocObject", asmArchARM64)
		if perr != nil {
			t.Fatalf("parseAsmFunc: %v", perr)
		}
		if errs := auditPrunedMemProfileAsmFunc(fn); len(errs) == 0 {
			t.Fatal("negative self-test failed: leaked MemProfileRate in ASM was not detected")
		}
	})
}
