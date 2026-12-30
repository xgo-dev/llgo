package irgate_test

import (
	"context"
	"os"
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

const autovecGateProgram = `package main

//go:noinline
func asciiUpperAutoVec(dst, src []byte) int {
	n := len(src)
	if len(dst) < n {
		n = len(dst)
	}
	if n == 0 {
		return 0
	}
	_ = dst[n-1]
	_ = src[n-1]
	changed := 0
	for i := 0; i < n; i++ {
		c := src[i]
		if c >= 'a' && c <= 'z' {
			dst[i] = c - 32
			changed++
		} else {
			dst[i] = c
		}
	}
	return changed
}

//go:noinline
func asciiUpperNoHint(dst, src []byte) int {
	n := len(src)
	if len(dst) < n {
		n = len(dst)
	}
	changed := 0
	for i := 0; i < n; i++ {
		c := src[i]
		if c >= 'a' && c <= 'z' {
			dst[i] = c - 32
			changed++
		} else {
			dst[i] = c
		}
	}
	return changed
}

//go:noinline
func relu2GateF32(dst, src []float32) {
	n := len(src)
	if len(dst) < n {
		n = len(dst)
	}
	if n == 0 {
		return
	}
	_ = dst[n-1]
	_ = src[n-1]
	for i := 0; i < n; i++ {
		x := src[i]
		if x > 0 {
			dst[i] = x * x
		} else {
			dst[i] = 0
		}
	}
}

//go:noinline
func dotAutoVecF32(a, b []float32) float32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n == 0 {
		return 0
	}
	n4 := n &^ 3
	a4 := a[:n4]
	b4 := b[:n4]
	var s0, s1, s2, s3 float32
	for i := 0; i < n4; i += 4 {
		sa := a4[i : i+4 : i+4]
		sb := b4[i : i+4 : i+4]
		s0 += sa[0] * sb[0]
		s1 += sa[1] * sb[1]
		s2 += sa[2] * sb[2]
		s3 += sa[3] * sb[3]
	}
	for i := n4; i < n; i++ {
		s0 += a[i] * b[i]
	}
	return (s0 + s1) + (s2 + s3)
}

//go:noinline
func saxpyAutoVecF32(alpha float32, x, y []float32) {
	n := len(x)
	if len(y) < n {
		n = len(y)
	}
	if n == 0 {
		return
	}
	_ = x[n-1]
	_ = y[n-1]
	for i := 0; i < n; i++ {
		y[i] = alpha*x[i] + y[i]
	}
}

//go:noinline
func sumAutoVecI32(a []int32) int32 {
	n := len(a)
	if n == 0 {
		return 0
	}
	_ = a[n-1]
	var sum int32
	for i := 0; i < n; i++ {
		sum += a[i]
	}
	return sum
}

func main() {
	done := make(chan struct{})
	go func() { close(done) }()
	<-done

	src := make([]byte, 256)
	dst := make([]byte, 256)
	for i := range src {
		src[i] = byte('A' + (i % 58))
	}
	n1 := asciiUpperAutoVec(dst, src)
	n2 := asciiUpperNoHint(dst, src)

	fx := make([]float32, 256)
	fy := make([]float32, 256)
	for i := range fx {
		fx[i] = float32((i&31)-16) * 0.25
		fy[i] = float32(i & 7)
	}
	relu2GateF32(fy, fx)
	d := dotAutoVecF32(fx, fy)
	saxpyAutoVecF32(0.5, fx, fy)

	ints := make([]int32, 256)
	for i := range ints {
		ints[i] = int32(i - 128)
	}
	s := sumAutoVecI32(ints)
	println(n1, n2, int(d), int(fy[0]), s)
}
`

// TestE2E_AutoVecSIMDRegressionGates compiles canonical pure-scalar SIMD
// kernels (including branchy counted loops asciiUpperAutoVec, asciiUpperNoHint,
// and relu2GateF32) through the full LLGo -O2 pipeline WITH cooperative loop
// preemption active (LoopPreemptActive() == true), and asserts:
//  1. GoIR prove eliminates all redundant bounds checks before preempt strip-mining.
//  2. Cooperative loop preemption polls remain present in every strip-mined loop.
//  3. LLVM -O2 emits genuine NEON SIMD instructions on darwin/arm64 and genuine
//     SSE2 + AVX2 SIMD instructions on linux/amd64 (no scalar fallback).
func TestE2E_AutoVecSIMDRegressionGates(t *testing.T) {
	t.Parallel()
	_, be := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/autovecgate\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(autovecGateProgram), 0o644); err != nil {
		t.Fatal(err)
	}

	type kernelExpect struct {
		name     string
		wantNoBC bool
		arm64REs []*regexp.Regexp
		sse2REs  []*regexp.Regexp
		avx2REs  []*regexp.Regexp
	}
	kernels := []kernelExpect{
		{
			name:     "asciiUpperAutoVec",
			wantNoBC: true,
			arm64REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\badd\.16b\b`),
				regexp.MustCompile(`(?i)\bcmhi\.16b\b`),
			},
			sse2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bpaddb\b`),
				regexp.MustCompile(`(?i)\b(pmaxub|pcmpgtb|pminub)\b`),
			},
			avx2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bvpaddb\b`),
				regexp.MustCompile(`(?i)\b(vpmaxub|vpcmpgtb|vpminub)\b`),
			},
		},
		{
			name:     "asciiUpperNoHint",
			wantNoBC: true,
			arm64REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\badd\.16b\b`),
				regexp.MustCompile(`(?i)\bcmhi\.16b\b`),
			},
			sse2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bpaddb\b`),
				regexp.MustCompile(`(?i)\b(pmaxub|pcmpgtb|pminub)\b`),
			},
			avx2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bvpaddb\b`),
				regexp.MustCompile(`(?i)\b(vpmaxub|vpcmpgtb|vpminub)\b`),
			},
		},
		{
			name:     "relu2GateF32",
			wantNoBC: true,
			arm64REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bfmul\.4s\b`),
				regexp.MustCompile(`(?i)\b(fcmgt\.4s|fmaxnm\.4s|fmax\.4s)\b`),
			},
			sse2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bmulps\b`),
				regexp.MustCompile(`(?i)\b(cmpltps|cmpnleps|maxps)\b`),
			},
			avx2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bvmulps\b`),
				regexp.MustCompile(`(?i)\b(vcmpltps|vcmpnleps|vmaxps)\b`),
			},
		},
		{
			name:     "dotAutoVecF32",
			wantNoBC: true,
			arm64REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\b(fmul\.4s|fmla\.4s)\b`),
			},
			sse2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bmulps\b`),
			},
			avx2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\b(vfmadd\d+ps|vmulps)\b`),
			},
		},
		{
			name:     "saxpyAutoVecF32",
			wantNoBC: true,
			arm64REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\b(fmla\.4s|fmul\.4s)\b`),
			},
			sse2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bmulps\b`),
				regexp.MustCompile(`(?i)\baddps\b`),
			},
			avx2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\b(vfmadd\d+ps|vmulps)\b`),
			},
		},
		{
			name:     "sumAutoVecI32",
			wantNoBC: true,
			arm64REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\badd\.4s\b`),
			},
			sse2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bpaddd\b`),
			},
			avx2REs: []*regexp.Regexp{
				regexp.MustCompile(`(?i)\bvpaddd\b`),
			},
		},
	}

	type targetCase struct {
		name     string
		goos     string
		goarch   string
		features string
		mode     string // "arm64", "sse2", "avx2"
	}
	targets := []targetCase{
		{name: "darwin_arm64_neon", goos: "darwin", goarch: "arm64", mode: "arm64"},
		{name: "linux_amd64_sse2", goos: "linux", goarch: "amd64", mode: "sse2"},
		{name: "linux_amd64_avx2", goos: "linux", goarch: "amd64", features: "+avx2,+fma", mode: "avx2"},
	}

	for _, tc := range targets {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			specCopy := *spec
			if tc.features != "" {
				specCopy.Features = tc.features
			}
			cfg := build.Config{
				Dir:       srcDir,
				Mode:      build.ModeExe,
				Target:    &specCopy,
				OptLevel:  build.OptO2,
				GCProfile: "precise",
				CoroMode:  "stackless",
			}
			arts, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s): %v", tc.name, err)
			}
			mainArt := arts["main"]
			if mainArt == nil || mainArt.IR == "" {
				t.Fatalf("%s: missing main package IR", tc.name)
			}
			if mainArt.Facts == nil || !mainArt.Facts.LoopPreemptActive() {
				t.Fatalf("%s: expected LoopPreemptActive() == true", tc.name)
			}

			for _, k := range kernels {
				sym := "main." + k.name
				fnIR := llvm.ExtractFuncIR(mainArt.IR, sym)
				if fnIR == "" {
					t.Fatalf("%s: missing LLVM IR for %s", tc.name, sym)
				}
				if k.wantNoBC && strings.Contains(fnIR, "runtime.checkBounds") {
					t.Fatalf("%s: %s unexpectedly retained runtime.checkBounds in pre-O2 IR:\n%s", tc.name, sym, fnIR)
				}
				if !strings.Contains(fnIR, "runtime.rtPreemptFlag") {
					t.Fatalf("%s: %s lost cooperative loop preemption poll (runtime.rtPreemptFlag):\n%s", tc.name, sym, fnIR)
				}
			}

			if !be.SupportsIR21Clang() {
				t.Skipf("skipping -O2 asm check for %s (clang=%q ver=%q major=%d; requires non-Apple LLVM >= 21)",
					tc.name, be.ClangPath(), be.ClangVersion(), be.ClangMajorVersion())
			}
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			asm, stderr, err := be.CompileIRToAsm(ctx, mainArt.IR, backend.Options{
				Target:   &specCopy,
				OptLevel: backend.OptO2,
			})
			if err != nil {
				if strings.Contains(stderr, "unable to create target") || strings.Contains(stderr, "unknown target") {
					t.Skipf("clang lacks cross-target %s", specCopy.Triple)
				}
				t.Fatalf("CompileIRToAsm(%s): %v\n%s", tc.name, err, stderr)
			}

			for _, k := range kernels {
				sym := "main." + k.name
				fnAsm := extractAutoVecAsmFunc(asm, sym, tc.goos == "darwin")
				if fnAsm == "" {
					t.Fatalf("%s: missing asm section for %s", tc.name, sym)
				}
				if !strings.Contains(fnAsm, "rtPreemptFlag") {
					t.Fatalf("%s: %s asm lost cooperative rtPreemptFlag poll:\n%s", tc.name, sym, fnAsm)
				}
				var wantREs []*regexp.Regexp
				switch tc.mode {
				case "arm64":
					wantREs = k.arm64REs
				case "sse2":
					wantREs = k.sse2REs
				case "avx2":
					wantREs = k.avx2REs
				}
				for _, re := range wantREs {
					if !re.MatchString(fnAsm) {
						t.Errorf("%s: %s failed SIMD auto-vectorization gate (missing %s):\n%s",
							tc.name, sym, re.String(), fnAsm)
					}
				}
			}
		})
	}
}

func extractAutoVecAsmFunc(asm, sym string, darwin bool) string {
	want, alt := `"`+sym+`":`, sym+":"
	endMark := "# -- End function"
	if darwin {
		want, alt = `"_`+sym+`":`, "_"+sym+":"
		endMark = "; -- End function"
	}
	lines := strings.Split(asm, "\n")
	start := -1
	for i, l := range lines {
		tr := strings.TrimSpace(l)
		if strings.HasPrefix(tr, want) || strings.HasPrefix(tr, alt) {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	var b strings.Builder
	for i := start; i < len(lines); i++ {
		b.WriteString(lines[i])
		b.WriteByte('\n')
		if i > start && strings.HasPrefix(strings.TrimSpace(lines[i]), endMark) {
			break
		}
	}
	return b.String()
}
