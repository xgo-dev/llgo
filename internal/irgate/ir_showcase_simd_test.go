package irgate_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func runSIMDShowcase(t *testing.T, env *showcaseEnv) {
	t.Helper()
	if _, statErr := os.Stat(filepath.Join(runtime.GOROOT(), "src", "simd", "archsimd")); statErr != nil {
		t.Skip("GOROOT lacks Go 1.27 simd/archsimd")
	}
	simdDir := t.TempDir()
	writeTestFile(t, simdDir, "go.mod", "module example.com/simdshowcase\n\ngo 1.27\n")
	writeTestFile(t, simdDir, "main.go", simdShowcaseSrc)
	simdArts := env.inspectO2WithTags(t, simdDir, []string{"goexperiment.simd"})
	simdVerifyErr := verifyArtifactsParallel(env.clangPath, simdArts)
	simdMod := parseIRModule(simdArts["main"].IR)
	simdDirectFn := simdMod.funcs["main.ShowcaseSIMDDirectAndMasks"]
	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"simdO2": simdMod})

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}
	add("simd_archsimd:opt_verify_O2_all_modules", simdVerifyErr == nil, fmt.Sprintf("%v", simdVerifyErr))
	add("simd_archsimd:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
	add("simd_archsimd:hw_vector_ops_emitted",
		simdDirectFn != nil &&
			strings.Contains(simdDirectFn.raw, "add <4 x i32>") &&
			strings.Contains(simdDirectFn.raw, "llvm.smax.v4i32") &&
			strings.Contains(simdDirectFn.raw, "llvm.sadd.sat.v8i16") &&
			strings.Contains(simdDirectFn.raw, "llvm.sqrt.v4f32"),
		"ShowcaseSIMDDirectAndMasks must emit native LLVM vector ops")

	simdSnap := buildFullIRSnapshot(simdMod, []string{
		"main.ShowcaseSIMDDirectAndMasks",
		"main.ShowcaseSIMD5FormsAndFMV",
	})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "simd_archsimd.ir.snap"), simdSnap)
	enforceIRRatchet(t, "IR Showcase: simd_archsimd", checks, nil)
}
