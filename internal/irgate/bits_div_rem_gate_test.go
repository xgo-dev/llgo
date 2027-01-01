package irgate_test

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/target"
)

const bitsDivRemGateSrc = `package main

import "math/bits"

//go:noinline
func BitsDiv64(hi, lo, y uint64) (uint64, uint64) {
	return bits.Div64(hi, lo, y)
}

//go:noinline
func BitsRem64(hi, lo, y uint64) uint64 {
	return bits.Rem64(hi, lo, y)
}

//go:noinline
func BitsDiv(hi, lo, y uint) (uint, uint) {
	return bits.Div(hi, lo, y)
}

//go:noinline
func BitsRem(hi, lo, y uint) uint {
	return bits.Rem(hi, lo, y)
}

//go:noinline
func BitsDiv32(hi, lo, y uint32) (uint32, uint32) {
	return bits.Div32(hi, lo, y)
}

//go:noinline
func BitsRem32(hi, lo, y uint32) uint32 {
	return bits.Rem32(hi, lo, y)
}

//go:noinline
func BitsDiv64Recover(hi, lo, y uint64) (q, r uint64, msg string) {
	defer func() {
		if rec := recover(); rec != nil {
			if err, ok := rec.(error); ok {
				msg = err.Error()
			}
		}
	}()
	q, r = bits.Div64(hi, lo, y)
	return q, r, ""
}

func main() {
	q64, r64 := BitsDiv64(1, 2, 3)
	rem64 := BitsRem64(5, 2, 3)
	qw, rw := BitsDiv(1, 2, 3)
	remw := BitsRem(5, 2, 3)
	q32, r32 := BitsDiv32(1, 2, 3)
	rem32 := BitsRem32(5, 2, 3)
	qr, rr, msg := BitsDiv64Recover(1, 0, 1)
	println(q64, r64, rem64, qw, rw, remw, q32, r32, rem32, qr, rr, msg)
}
`

var (
	reX86Divq    = regexp.MustCompile(`(?m)^\s*divq\b`)
	reArm64UDivX = regexp.MustCompile(`(?m)^\s*udiv\s+x\d+,\s*x\d+,\s*x\d+`)
)

func TestBitsDivRemIntrinsicSnapshotAndAsmGate(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)
	drv, be := sharedTestDriverWithBackend(t)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/bitsdivremgate\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", bitsDivRemGateSrc)

	// 1. Deterministic linux/amd64 -O2 IR snapshot + LLVM verifier + poison checks.
	linArts := env.inspectO2(t, dir)
	verifyErr := verifyArtifactsParallel(env.clangPath, linArts)
	linMod := parseIRModule(linArts["main"].IR)
	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"linO2": linMod})

	div64Fn := linMod.funcs["main.BitsDiv64"]
	rem64Fn := linMod.funcs["main.BitsRem64"]
	divFn := linMod.funcs["main.BitsDiv"]
	remFn := linMod.funcs["main.BitsRem"]
	div32Fn := linMod.funcs["main.BitsDiv32"]
	rem32Fn := linMod.funcs["main.BitsRem32"]
	recFn := linMod.funcs["main.BitsDiv64Recover"]

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}
	add("bits_div_rem:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
	add("bits_div_rem:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
	add("bits_div_rem:amd64_div64_inline_divq_and_guards",
		div64Fn != nil &&
			strings.Contains(div64Fn.raw, `asm "divq $4"`) &&
			strings.Contains(div64Fn.raw, "runtime.panicdivide") &&
			strings.Contains(div64Fn.raw, "runtime.panicoverflow") &&
			!strings.Contains(div64Fn.raw, "math/bits.Div64") &&
			!strings.Contains(div64Fn.raw, "__udivti3") &&
			hasNoResume(linMod, "main.BitsDiv64"),
		"BitsDiv64 on linux/amd64 must emit divq + panicdivide + panicoverflow with zero calls to math/bits.Div64")
	add("bits_div_rem:amd64_rem64_inline_divq_no_overflow_panic",
		rem64Fn != nil &&
			strings.Contains(rem64Fn.raw, `asm "divq $4"`) &&
			strings.Contains(rem64Fn.raw, "runtime.panicdivide") &&
			!strings.Contains(rem64Fn.raw, "runtime.panicoverflow") &&
			!strings.Contains(rem64Fn.raw, "math/bits.Rem64") &&
			hasNoResume(linMod, "main.BitsRem64"),
		"BitsRem64 on linux/amd64 must emit divq + panicdivide and NEVER panicoverflow")
	add("bits_div_rem:amd64_div_rem_word_inline_divq",
		divFn != nil && remFn != nil &&
			strings.Contains(divFn.raw, `asm "divq $4"`) &&
			strings.Contains(remFn.raw, `asm "divq $4"`) &&
			!strings.Contains(divFn.raw, "math/bits.Div") &&
			!strings.Contains(remFn.raw, "math/bits.Rem"),
		"BitsDiv/BitsRem on linux/amd64 must emit divq inline")
	add("bits_div_rem:amd64_div32_rem32_widen_i64_udiv_urem",
		div32Fn != nil && rem32Fn != nil &&
			strings.Contains(div32Fn.raw, "udiv i64") &&
			strings.Contains(div32Fn.raw, "urem i64") &&
			strings.Contains(div32Fn.raw, "runtime.panicdivide") &&
			strings.Contains(div32Fn.raw, "runtime.panicoverflow") &&
			strings.Contains(rem32Fn.raw, "urem i64") &&
			strings.Contains(rem32Fn.raw, "runtime.panicdivide") &&
			!strings.Contains(rem32Fn.raw, "runtime.panicoverflow") &&
			!strings.Contains(div32Fn.raw, "math/bits.Div32") &&
			!strings.Contains(rem32Fn.raw, "math/bits.Rem32"),
		"BitsDiv32/BitsRem32 must lower inline to widened i64 udiv/urem")
	add("bits_div_rem:amd64_defer_recover_retflag_traps",
		recFn != nil &&
			!strings.Contains(recFn.raw, `invoke void @"runtime.panicdivide"`) &&
			!strings.Contains(recFn.raw, `invoke void @"runtime.panicoverflow"`) &&
			strings.Contains(recFn.raw, `call void @"runtime.panicdivide"`) &&
			strings.Contains(recFn.raw, `call void @"runtime.panicoverflow"`) &&
			strings.Contains(recFn.raw, `runtime.ehTakeUnwind`),
		"BitsDiv64Recover must route panicdivide and panicoverflow via Tier-2 Return-Flag calls (not invoke) to ehTakeUnwind")

	snap := buildFullIRSnapshot(linMod, []string{
		"main.BitsDiv64",
		"main.BitsRem64",
		"main.BitsDiv",
		"main.BitsRem",
		"main.BitsDiv32",
		"main.BitsRem32",
		"main.BitsDiv64Recover",
	})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "bits_div_rem.ir.snap"), snap)
	enforceIRRatchet(t, "Bits Div/Rem Intrinsics Gate", checks, nil)

	// 2. Instruction-level -O2 ASM gates on linux/amd64 and darwin/arm64.
	if !be.SupportsIR21Clang() {
		t.Skipf("skipping target asm checks (clang=%q ver=%q major=%d; requires non-Apple LLVM >= 21)",
			be.ClangPath(), be.ClangVersion(), be.ClangMajorVersion())
	}

	armSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve(darwin/arm64): %v", err)
	}
	armArts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      dir,
		Target:   armSpec,
		OptLevel: build.OptO2,
		TrimPath: true,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(darwin/arm64): %v", err)
	}
	armMod := parseIRModule(armArts["main"].IR)
	if armPoison := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"armO2": armMod}); len(armPoison) > 0 {
		t.Fatalf("darwin/arm64 poison/undef errors: %s", strings.Join(armPoison, "; "))
	}
	if fn := armMod.funcs["main.BitsDiv32"]; fn == nil || !strings.Contains(fn.raw, "udiv i64") || strings.Contains(fn.raw, "math/bits.Div32") {
		t.Fatalf("darwin/arm64 BitsDiv32 must lower inline to i64 udiv:\n%v", fn)
	}
	if fn := armMod.funcs["main.BitsRem32"]; fn == nil || !strings.Contains(fn.raw, "urem i64") || strings.Contains(fn.raw, "math/bits.Rem32") {
		t.Fatalf("darwin/arm64 BitsRem32 must lower inline to i64 urem:\n%v", fn)
	}
	if strings.Contains(armArts["main"].IR, "__udivti3") || strings.Contains(armArts["main"].IR, "__umodti3") {
		t.Fatalf("darwin/arm64 IR must never reference __udivti3/__umodti3")
	}

	for _, tc := range []struct {
		name   string
		spec   *target.Spec
		irText string
	}{
		{"linux_amd64", env.linSpec, linArts["main"].IR},
		{"darwin_arm64", armSpec, armArts["main"].IR},
	} {
		tc := tc
		t.Run("asm_"+tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			asmO2, stderr, err := be.CompileIRToAsm(ctx, tc.irText, backend.Options{Target: tc.spec, OptLevel: backend.OptO2})
			if err != nil {
				if strings.Contains(stderr, "unable to create target") || strings.Contains(stderr, "unknown target") {
					t.Skipf("clang lacks cross-target %s", tc.spec.Triple)
				}
				t.Fatalf("CompileIRToAsm(%s): %v\n%s", tc.name, err, stderr)
			}
			isDarwin := tc.spec.GOOS == "darwin"
			for _, sym := range []string{"main.BitsDiv64", "main.BitsRem64", "main.BitsDiv", "main.BitsRem", "main.BitsDiv32", "main.BitsRem32"} {
				fnAsm := extractAutoVecAsmFunc(asmO2, sym, isDarwin)
				if fnAsm == "" {
					t.Fatalf("%s: missing asm for %s", tc.name, sym)
				}
				if strings.Contains(fnAsm, "__udivti3") || strings.Contains(fnAsm, "__umodti3") {
					t.Fatalf("%s: %s must never call __udivti3/__umodti3:\n%s", tc.name, sym, fnAsm)
				}
				if tc.spec.GOARCH == "amd64" {
					if !reX86Divq.MatchString(fnAsm) {
						t.Fatalf("%s: %s expected hardware divq instruction:\n%s", tc.name, sym, fnAsm)
					}
					if strings.Contains(fnAsm, "math/bits.") {
						t.Fatalf("%s: %s must not call out-of-line math/bits fallback:\n%s", tc.name, sym, fnAsm)
					}
				} else if sym == "main.BitsDiv32" || sym == "main.BitsRem32" {
					if !reArm64UDivX.MatchString(fnAsm) {
						t.Fatalf("%s: %s expected 64-bit udiv xN instruction:\n%s", tc.name, sym, fnAsm)
					}
					if strings.Contains(fnAsm, "math/bits.") {
						t.Fatalf("%s: %s must not call out-of-line math/bits fallback:\n%s", tc.name, sym, fnAsm)
					}
				}
			}
		})
	}
}
