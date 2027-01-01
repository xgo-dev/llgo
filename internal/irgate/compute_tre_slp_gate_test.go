package irgate_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

const computeTRESLPGateSrc = `package main

import "math"

//go:noinline
func fib(n int) int64 {
	if n < 2 {
		return int64(n)
	}
	return fib(n-1) + fib(n-2)
}

type body struct {
	x, y, z    float64
	vx, vy, vz float64
	mass       float64
}

const (
	solarMass   = 4 * math.Pi * math.Pi
	daysPerYear = 365.24
)

func initBodies() [5]body {
	b := [5]body{
		{mass: solarMass},
		{
			x: 4.84143144246472090e+00, y: -1.16032004402742839e+00, z: -1.03622044471123109e-01,
			vx: 1.66007664274403694e-03 * daysPerYear, vy: 7.69901118419740425e-03 * daysPerYear, vz: -6.90460016972063023e-05 * daysPerYear,
			mass: 9.54791938424326609e-04 * solarMass,
		},
		{
			x: 8.34336671824457987e+00, y: 4.12479856412430479e+00, z: -4.03523417114321381e-01,
			vx: -2.76742510726862411e-03 * daysPerYear, vy: 4.99852801234917238e-03 * daysPerYear, vz: 2.30417297573763929e-05 * daysPerYear,
			mass: 2.85885980666130812e-04 * solarMass,
		},
		{
			x: 1.28943695621391310e+01, y: -1.51111514016986312e+01, z: -2.23307578892655734e-01,
			vx: 2.96460137564761618e-03 * daysPerYear, vy: 2.37847173959480950e-03 * daysPerYear, vz: -2.96589568540237556e-05 * daysPerYear,
			mass: 4.36624404335156298e-05 * solarMass,
		},
		{
			x: 1.53796971148509165e+01, y: -2.59193146099879641e+01, z: 1.79258772950371181e-01,
			vx: 2.68067772490389322e-03 * daysPerYear, vy: 1.62824170038242295e-03 * daysPerYear, vz: -9.51592254519715870e-05 * daysPerYear,
			mass: 5.15138902046611451e-05 * solarMass,
		},
	}
	var px, py, pz float64
	for i := range b {
		px += b[i].vx * b[i].mass
		py += b[i].vy * b[i].mass
		pz += b[i].vz * b[i].mass
	}
	b[0].vx = -px / solarMass
	b[0].vy = -py / solarMass
	b[0].vz = -pz / solarMass
	return b
}

func advanceBodies(b *[5]body, dt float64) {
	for i := 0; i < 5; i++ {
		bi := &b[i]
		for j := i + 1; j < 5; j++ {
			bj := &b[j]
			dx := bi.x - bj.x
			dy := bi.y - bj.y
			dz := bi.z - bj.z
			d2 := dx*dx + dy*dy + dz*dz
			mag := dt / (d2 * math.Sqrt(d2))
			mi := bi.mass * mag
			mj := bj.mass * mag
			bi.vx -= dx * mj
			bi.vy -= dy * mj
			bi.vz -= dz * mj
			bj.vx += dx * mi
			bj.vy += dy * mi
			bj.vz += dz * mi
		}
	}
	for i := 0; i < 5; i++ {
		b[i].x += dt * b[i].vx
		b[i].y += dt * b[i].vy
		b[i].z += dt * b[i].vz
	}
}

func bodyEnergy(b *[5]body) float64 {
	var e float64
	for i := 0; i < 5; i++ {
		bi := &b[i]
		e += 0.5 * bi.mass * (bi.vx*bi.vx + bi.vy*bi.vy + bi.vz*bi.vz)
		for j := i + 1; j < 5; j++ {
			bj := &b[j]
			dx := bi.x - bj.x
			dy := bi.y - bj.y
			dz := bi.z - bj.z
			e -= (bi.mass * bj.mass) / math.Sqrt(dx*dx+dy*dy+dz*dz)
		}
	}
	return e
}

func runNBody(steps int) int64 {
	b := initBodies()
	for i := 0; i < steps; i++ {
		advanceBodies(&b, 0.01)
	}
	return int64(math.Round(bodyEnergy(&b) * 1e6))
}

func main() {
	println(fib(25), fib(36), runNBody(50_000), runNBody(5_000_000))
}
`

var (
	reAttrDefLine     = regexp.MustCompile(`^attributes #(\d+) = \{ (.*) \}$`)
	reFuncAttrID      = regexp.MustCompile(`#(\d+)\b`)
	reIRFibCall       = regexp.MustCompile(`\bcall\b[^\n]*@"?main\.fib"?\(`)
	reIRVecFPOp       = regexp.MustCompile(`\b(fadd|fsub|fmul|fdiv)\b[^\n]*<\d+ x double>|\bllvm\.fmuladd\.v\d+f64\b|\bshufflevector\b|\bextractelement\b|\binsertelement\b`)
	reIRAlloca        = regexp.MustCompile(`\balloca\b`)
	reArm64FibBL      = regexp.MustCompile(`(?i)\bbl\s+_?"?main\.fib"?\b`)
	reArm64FrameSub   = regexp.MustCompile(`(?i)\bstp\s+x\d+,\s*x\d+,\s*\[sp,\s*#-(\d+)\]!`)
	reArm64Vec2DAll   = regexp.MustCompile(`(?i)\.2d\b`)
	reArm64Vec2DArith = regexp.MustCompile(`(?i)\b(fsub|fmul|fadd|fmla|fmls|dup)\.2d\b|\bmov\.d\b`)
	reArm64FSqrt      = regexp.MustCompile(`(?i)\bfsqrt\b`)
	reAmd64FibCall    = regexp.MustCompile(`(?i)\bcallq?\s+"?main\.fib"?\b`)
	reAmd64Sqrt       = regexp.MustCompile(`(?i)\bv?sqrt[sp]d\b`)
)

func extractResolvedFuncAttrs(irText, funcRaw string) string {
	firstLine, _, _ := strings.Cut(funcRaw, "\n")
	m := reFuncAttrID.FindStringSubmatch(firstLine)
	if len(m) != 2 {
		return ""
	}
	wantID := m[1]
	for _, line := range strings.Split(strings.ReplaceAll(irText, "\r\n", "\n"), "\n") {
		am := reAttrDefLine.FindStringSubmatch(strings.TrimSpace(line))
		if len(am) == 3 && am[1] == wantID {
			return am[2]
		}
	}
	return ""
}

func buildComputeTRESLPSnapshot(irText string, mod *parsedIRModule, funcNames []string) string {
	var b strings.Builder
	b.WriteString("; LLGo Canonical Normalized LLVM IR Snapshot (target: linux/amd64, -O2)\n")
	b.WriteString("; Regenerate intentionally with: go test ./internal/irgate -run TestComputeTRESLPGate -update-ir-snapshots\n\n")
	for _, name := range funcNames {
		fn, ok := mod.funcs[name]
		if !ok {
			fmt.Fprintf(&b, "; MISSING FUNCTION: %s\n\n", name)
			continue
		}
		if attrs := extractResolvedFuncAttrs(irText, fn.raw); attrs != "" {
			fmt.Fprintf(&b, "; attrs @%q = { %s }\n", name, attrs)
		}
		b.WriteString(normalizeFuncBodyIR(fn.raw))
		b.WriteString("\n\n")
	}
	return b.String()
}

func runOptPipeline(t *testing.T, optPath, passes, irText string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, optPath, "-passes="+passes, "-S", "-")
	cmd.Stdin = strings.NewReader(irText)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("opt -passes=%s failed: %v\n%s", passes, err, stderr.String())
	}
	return stdout.String()
}

func findMatchingOpt(clangPath string) string {
	clangMajor := toolLLVMMajor(clangPath)
	for _, cand := range llvmToolCandidates("opt", clangPath, clangMajor) {
		if p, err := exec.LookPath(cand); err == nil {
			if clangMajor == "" || toolLLVMMajor(p) == clangMajor {
				return p
			}
		}
	}
	return ""
}

// TestComputeTRESLPGate locks both:
//  1. Normalized LLGo-emitted LLVM IR + function attributes for fib and nbody
//     in testdata/ir_snapshots/compute_tre_slp.ir.snap (100% deterministic
//     across Linux LLVM 22, macOS LLVM 23, and Windows LLVM 22).
//  2. Post-opt (-O2 / -O3) LLVM IR and target assembly structural performance
//     gates proving Tail-Recursion Elimination on fib (<= 1 recursive call,
//     <= 32B ARM64 frame) and clean scalar SROA on nbody at -O3 (no
//     pathological over-SLP explosion relative to -O2).
func TestComputeTRESLPGate(t *testing.T) {
	t.Parallel()
	_, be := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/computegate\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(computeTRESLPGateSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Canonical linux/amd64 normalized IR snapshot lock.
	amd64Spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}
	artsAmd64, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:       srcDir,
		Mode:      build.ModeExe,
		Target:    amd64Spec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(linux/amd64): %v", err)
	}
	mainIR := artsAmd64["main"].IR
	if mainIR == "" {
		t.Fatal("missing main IR for linux/amd64")
	}
	if err := verifyLLVMIRModule(be.ClangPath(), "compute_tre_slp:main", mainIR); err != nil {
		t.Fatalf("verifyLLVMIRModule: %v", err)
	}
	modAmd64 := parseIRModule(mainIR)
	snap := buildComputeTRESLPSnapshot(mainIR, modAmd64, []string{"main.fib", "main.runNBody"})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "compute_tre_slp.ir.snap"), snap)

	// 2. Post-opt (-O2 / -O3) LLVM IR structural assertions (LLVM 22 & 23 tolerant).
	// On linux/amd64 SSE2, Clang -O3 legitimately pairs scalar SROA sqrts into
	// <2 x double> sqrtpd while eliminating the [5]body stack alloca completely;
	// on darwin/arm64 (apple-m1), clean SROA emits 0 vector FP/shuffle ops.
	optPath := findMatchingOpt(be.ClangPath())
	if optPath != "" && be.SupportsIR21Clang() {
		optO2 := runOptPipeline(t, optPath, "default<O2>", mainIR)
		fibO2 := llvm.ExtractFuncIR(optO2, "main.fib")
		if fibO2 == "" {
			t.Fatal("post-O2 IR missing main.fib")
		}
		if nCalls := len(reIRFibCall.FindAllString(fibO2, -1)); nCalls > 1 {
			t.Fatalf("post-O2 main.fib has %d recursive calls, want <= 1 (TRE regression):\n%s", nCalls, fibO2)
		}

		optO3 := runOptPipeline(t, optPath, "default<O3>", mainIR)
		nbodyO3 := llvm.ExtractFuncIR(optO3, "main.runNBody")
		if nbodyO3 == "" {
			t.Fatal("post-O3 IR missing main.runNBody")
		}
		if reIRAlloca.MatchString(nbodyO3) {
			t.Fatalf("post-O3 linux/amd64 main.runNBody failed SROA (retained stack alloca):\n%s", nbodyO3)
		}
	}

	if !be.SupportsIR21Clang() {
		t.Skipf("skipping target asm checks (clang=%q ver=%q major=%d; requires non-Apple LLVM >= 21)",
			be.ClangPath(), be.ClangVersion(), be.ClangMajorVersion())
	}

	// 3. Target assembly structural gates on darwin/arm64 and linux/amd64.
	type asmTarget struct {
		name   string
		goos   string
		goarch string
	}
	for _, tc := range []asmTarget{
		{name: "darwin_arm64", goos: "darwin", goarch: "arm64"},
		{name: "linux_amd64", goos: "linux", goarch: "amd64"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			var irText string
			if tc.goos == "linux" && tc.goarch == "amd64" {
				irText = mainIR
			} else {
				arts, _, err := drv.InspectPackages(context.Background(), build.Config{
					Dir:       srcDir,
					Mode:      build.ModeExe,
					Target:    spec,
					OptLevel:  build.OptO2,
					GCProfile: "precise",
					CoroMode:  "stackless",
				}, false, ".")
				if err != nil {
					t.Fatalf("InspectPackages(%s): %v", tc.name, err)
				}
				irText = arts["main"].IR
			}

			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			asmO2, stderr2, err := be.CompileIRToAsm(ctx, irText, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				if strings.Contains(stderr2, "unable to create target") || strings.Contains(stderr2, "unknown target") {
					t.Skipf("clang lacks cross-target %s", spec.Triple)
				}
				t.Fatalf("CompileIRToAsm(-O2, %s): %v\n%s", tc.name, err, stderr2)
			}
			asmO3, stderr3, err := be.CompileIRToAsm(ctx, irText, backend.Options{Target: spec, OptLevel: backend.OptO3})
			if err != nil {
				if strings.Contains(stderr3, "unable to create target") || strings.Contains(stderr3, "unknown target") {
					t.Skipf("clang lacks cross-target %s", spec.Triple)
				}
				t.Fatalf("CompileIRToAsm(-O3, %s): %v\n%s", tc.name, err, stderr3)
			}

			isDarwin := tc.goos == "darwin"
			fibAsm := extractAutoVecAsmFunc(asmO2, "main.fib", isDarwin)
			if fibAsm == "" {
				t.Fatalf("%s: missing -O2 asm for main.fib", tc.name)
			}
			nbodyO2Asm := extractAutoVecAsmFunc(asmO2, "main.runNBody", isDarwin)
			nbodyO3Asm := extractAutoVecAsmFunc(asmO3, "main.runNBody", isDarwin)
			if nbodyO2Asm == "" || nbodyO3Asm == "" {
				t.Fatalf("%s: missing asm for main.runNBody (O2=%v O3=%v)", tc.name, nbodyO2Asm != "", nbodyO3Asm != "")
			}

			if tc.goarch == "arm64" {
				if optPath != "" {
					optO3Arm := runOptPipeline(t, optPath, "default<O3>", irText)
					nbodyO3IR := llvm.ExtractFuncIR(optO3Arm, "main.runNBody")
					if nbodyO3IR == "" {
						t.Fatalf("%s: post-O3 IR missing main.runNBody", tc.name)
					}
					if reIRAlloca.MatchString(nbodyO3IR) {
						t.Fatalf("%s: post-O3 main.runNBody failed SROA (retained stack alloca):\n%s", tc.name, nbodyO3IR)
					}
					if vecOps := reIRVecFPOp.FindAllString(nbodyO3IR, -1); len(vecOps) > 0 {
						t.Fatalf("%s: post-O3 main.runNBody emitted %d vector FP/shuffle ops (%v), want 0:\n%s",
							tc.name, len(vecOps), vecOps, nbodyO3IR)
					}
				}
				if nBL := len(reArm64FibBL.FindAllString(fibAsm, -1)); nBL != 1 {
					t.Fatalf("%s: main.fib -O2 has %d recursive bl calls, want 1 (TRE gate):\n%s", tc.name, nBL, fibAsm)
				}
				if m := reArm64FrameSub.FindStringSubmatch(fibAsm); len(m) == 2 && m[1] != "32" && m[1] != "16" {
					t.Fatalf("%s: main.fib -O2 frame size = %s bytes, want <= 32:\n%s", tc.name, m[1], fibAsm)
				}
				if strings.Contains(nbodyO3Asm, "advanceBodies") {
					t.Fatalf("%s: main.runNBody -O3 unexpectedly calls advanceBodies out-of-line", tc.name)
				}
				if arith2D := reArm64Vec2DArith.FindAllString(nbodyO3Asm, -1); len(arith2D) > 0 {
					t.Fatalf("%s: main.runNBody -O3 emitted %d vector .2d arith/shuffle ops (%v), want 0:\n%s",
						tc.name, len(arith2D), arith2D, nbodyO3Asm)
				}
				v2dO2 := len(reArm64Vec2DAll.FindAllString(nbodyO2Asm, -1))
				v2dO3 := len(reArm64Vec2DAll.FindAllString(nbodyO3Asm, -1))
				if v2dO3 > 8 || (v2dO2 > 0 && v2dO3 > v2dO2) {
					t.Fatalf("%s: main.runNBody -O3 .2d count = %d (O2=%d), want <= 8 and <= O2", tc.name, v2dO3, v2dO2)
				}
				if nSqrt := len(reArm64FSqrt.FindAllString(nbodyO3Asm, -1)); nSqrt > 20 {
					t.Fatalf("%s: main.runNBody -O3 fsqrt count = %d, want <= 20", tc.name, nSqrt)
				}
			} else {
				if nCall := len(reAmd64FibCall.FindAllString(fibAsm, -1)); nCall != 1 {
					t.Fatalf("%s: main.fib -O2 has %d recursive call instructions, want 1 (TRE gate):\n%s", tc.name, nCall, fibAsm)
				}
				if strings.Contains(nbodyO3Asm, "advanceBodies") {
					t.Fatalf("%s: main.runNBody -O3 unexpectedly calls advanceBodies out-of-line", tc.name)
				}
				if nSqrt := len(reAmd64Sqrt.FindAllString(nbodyO3Asm, -1)); nSqrt > 20 {
					t.Fatalf("%s: main.runNBody -O3 sqrt count = %d, want <= 20", tc.name, nSqrt)
				}
			}
		})
	}
}
